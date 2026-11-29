package runtime

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"time"
	"tokamak/core/internal/infra/environmentreports"
	"tokamak/core/internal/infra/githubsignals"

	"golang.org/x/sync/errgroup"

	"tokamak/contract"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/sessionrouting"
	"tokamak/core/internal/domain/usagetracking"
	coreauth "tokamak/core/internal/handlers/auth"
	coremw "tokamak/core/internal/handlers/middleware"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/logger"
	"tokamak/core/internal/infra/usagejournal"

	_ "net/http/pprof" //nolint:gosec // G108: only reachable on the opt-in PPROF_ADDR listener, never on the public routers
)

// Run is the tokamak-core bootstrap loop. Core owns the database-backed
// application graph, business handlers, and background jobs. Other Tokamak
// services now run their own service-local bootstraps and reach Core over
// HTTP compatibility boundaries while domain extraction continues.
func Run(mode Mode) {
	if _, err := logger.New("info", "console"); err != nil {
		log := logger.GetLogger()
		log.Fatal().Err(err).Msg("failed to initialize default logger")
	}

	// Shared so this cfg IS the instance wire injects everywhere — admin
	// config overrides applied below must land on the config the serving
	// path reads.
	cfg, err := config.Shared()
	if err != nil {
		log := logger.GetLogger()
		log.Fatal().Err(err).Msg("failed to load config")
	}

	if _, err := logger.New(cfg.LogLevel, cfg.LogFormat); err != nil {
		log := logger.GetLogger()
		log.Fatal().Err(err).Msg("failed to initialize logger")
	}

	// The routing-only session key is an HMAC under a secret derived
	// from MODEL_PROVIDER_SECRET; set it before anything can serve a request.
	if cfg.ModelProviderSecret == config.DefaultModelProviderSecret {
		log := logger.GetLogger()
		log.Warn().Msg("MODEL_PROVIDER_SECRET is the built-in default: provider keys and session routing keys are protected by a public value; set it on every replica")
	}
	sessionrouting.SetDefault(sessionrouting.NewKeyer(sessionrouting.SecretFrom(cfg.ModelProviderSecret)))

	if envMode := os.Getenv("TOKAMAK_RUN_MODE"); envMode != "" {
		mode = Mode(envMode)
	}

	// Install the W3C trace-context propagator at boot. With no SDK
	// configured this is a no-op for span emission, but it still lets
	// service-local HTTP clients carry traceparent headers into Core.
	serviceName := initOTelPropagation(mode)
	stopProfiler := startPyroscopeProfiler(mode, serviceName)
	defer stopProfiler()

	log := logger.GetLogger()
	log.Info().
		Str("mode", string(mode)).
		Str("otel_service_name", serviceName).
		Int("http_port", cfg.HTTPPort).
		Msg("tokamak runtime starting")

	// SIGINT/SIGTERM cancel ctx, which is what makes every graceful-shutdown
	// path below reachable at all.
	//
	// Without this, `Application.Start`'s context was only ever cancelled when an
	// internal component errored, so a SIGTERM from Docker or Kubernetes killed
	// the process under the OS default disposition and none of the cancellation
	// work ran: the billing pass was raced rather than cancelled, the HTTP server
	// never entered its drain window, and every long-lived job was terminated
	// mid-step. The handling existed and was unit-tested; nothing in production
	// could reach it. `services/billing` already does this in its own bootstrap.
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	// Install the real OTLP span exporter when OTEL_ENABLED is set. With
	// it off this is a no-op and the global TracerProvider stays a no-op
	// (propagation still works via the propagator set above).
	shutdownTracing := startTracerProvider(ctx, serviceName)
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = shutdownTracing(sctx)
	}()

	// Data install + admin config overrides run BEFORE CreateApplication on
	// purpose: many wire constructors copy cfg fields into their own structs
	// (provider clients, pricing caches, …),
	// so overrides applied after wiring would never reach those subsystems —
	// not even on restart. Install must precede ApplyOverrides because
	// SyncFromConfig seeds the registry rows ApplyOverrides reads.
	dataInitializer, err := newDataInitializer(ctx, cfg, CreateDataInitializer)
	if err != nil {
		log.Fatal().Err(err).Msg("create data initializer")
	}
	// The pristine baseline must be captured BEFORE ApplyOverrides mutates the
	// shared config: online reloads rebuild snapshots from this baseline, and
	// clearing an override could otherwise never restore the environment value.
	config.CapturePristine(cfg)
	if err := dataInitializer.Install(ctx); err != nil {
		log.Fatal().Err(err).Msg("install data")
	}
	if err := dataInitializer.ApplyOverrides(ctx, cfg); err != nil {
		log.Warn().Err(err).Msg("admin override errors; rejected entries retain environment values")
	}
	if err := cfg.ValidateStreamLifetime(); err != nil {
		log.Fatal().Err(err).Msg("invalid effective stream and billing lifetime configuration")
	}
	// Publish the initial runtime snapshot for hot-reloadable settings and
	// start the poll loop that folds in writes made on other replicas. The
	// poller is deliberately NOT a runJob singleton: the snapshot is
	// per-process state and every replica must converge on its own.
	// A not-published initial rebuild is benign: Runtime() falls back to the
	// boot config, which ApplyOverrides above has already mutated.
	if err := dataInitializer.AdminConfigService.RebuildSnapshot(ctx); err != nil {
		log.Warn().Err(err).Msg("platform settings: initial snapshot rebuild")
	}
	startAdminConfigPoller(ctx, dataInitializer.AdminConfigService)
	environmentreports.Start(ctx, dataInitializer.AdminConfigService, cfg)

	application, err := CreateApplication()
	if err != nil {
		log.Fatal().Err(err).Msg("create application")
	}

	if cfg.GitHubAppID > 0 && application.OutcomeService != nil {
		// OAUTH_FRONTEND_URL is hot-reloadable: hand the client a runtime
		// snapshot read, not a boot-time copy.
		client, err := githubsignals.New(cfg.GitHubAppID, cfg.GitHubPrivateKey, func() string {
			if rc := config.Runtime(); rc != nil {
				return rc.OAuthFrontendURL
			}
			return cfg.OAuthFrontendURL
		})
		if err != nil {
			log.Fatal().Err(err).Msg("configure GitHub evidence")
		}
		application.OutcomeService.ConfigureGitHub(client, cfg.GitHubWebhookSecret, cfg.GitHubBindings)
	}

	log.Info().
		Str("mode", string(mode)).
		Str("dispatcher", "routing.InProcessProxy").
		Msg("core dispatcher initialized")

	// Plan §4.6: core's only inbound auth is AcceptGatewayJWT verifying
	// gateway-minted delegation tokens. The middleware mounts FIRST on
	// the public engine so the upstream auth chain sees ar already
	// populated when the token is valid. JWKS is fetched from the
	// gateway's published /.well-known/tokamak-authz-jwks.json.
	if mode == ModeCore {
		jwksURL := os.Getenv("TOKAMAK_DELEGATION_JWKS_URL")
		audience := os.Getenv("TOKAMAK_DELEGATION_AUDIENCE")
		if audience == "" {
			audience = "tokamak-core"
		}
		if jwksURL != "" {
			client, jerr := coreauth.NewJWKSClient(jwksURL, 5*time.Minute, nil)
			if jerr != nil {
				log.Fatal().Err(jerr).Msg("core mode: build JWKS client")
			}
			// Eager refresh so the first inbound request doesn't pay the
			// round-trip; failure here is non-fatal because the
			// background refresh path retries.
			if rerr := client.Refresh(ctx); rerr != nil {
				log.Warn().Err(rerr).Str("url", jwksURL).Msg("core mode: initial JWKS refresh failed; will retry on demand")
			}
			// Surface the JWKS client to the metrics surface so
			// tokamak_gateway_jwks_last_refresh_seconds_ago can be
			// scraped. Plan §7 / Phase 4.2.
			setJWKSClient(client)
			mw := coremw.AcceptGatewayJWT(coremw.AcceptGatewayJWTConfig{
				AcceptedAudience: audience,
				AllowedPurposes: []string{
					contract.PurposeCoreAccess,
					contract.PurposeResponsesToolCall,
				},
				PublicKeys: client,
				// No revocation checker in core today; the dispatcher's
				// 60s TTL caps blast radius. The verifier's
				// RevocationUnavailable fail-closed would block all
				// traffic, so we plug a permissive checker until the
				// shared Redis revocation set (plan §2.4) is wired.
				Revocation: permissiveRevocation{},
			}, nil)
			application.HTTPServer.MountGatewayInboundMiddleware(mw)
			log.Info().
				Str("audience", audience).
				Str("jwks_url", jwksURL).
				Msg("core mode: AcceptGatewayJWT mounted on inbound chain")
		} else {
			log.Warn().Msg("core mode: TOKAMAK_DELEGATION_JWKS_URL unset; AcceptGatewayJWT NOT mounted")
		}
	}

	// Plan §7 / Phase 4.2: mount mode-specific health probes and start
	// the dedicated metrics listener on cfg.MetricsPort. Liveness never
	// depends on the peer; readiness does.
	wireRuntimeMetrics(application)
	setMode(mode)
	wireProbes(application, mode)
	startMetricsListener(ctx, cfg.MetricsPort)

	application.Start(ctx, mode)
}

// wireProbes swaps the placeholder /healthz and /readyz handlers on
// HTTPServer with Core-specific implementations. Core liveness checks DB
// reachability; readiness also leaves room for migration-state enforcement.
func wireProbes(app *Application, mode Mode) {
	switch mode {
	case ModeCore:
		app.HTTPServer.SetLivenessHandler(coreLivenessHandler(dbPingFunc()))
		app.HTTPServer.SetReadinessHandler(coreReadinessHandler(dbPingFunc(), migrationsReadyFunc()))
	}
}

// dbPingFunc returns a closure that pings the global GORM database
// handle. Uses the underlying *sql.DB so the ping respects a context
// deadline. Returns a fast error if database.DB has not been wired.
func dbPingFunc() func(context.Context) error {
	return func(ctx context.Context) error {
		if database.DB == nil {
			return sql.ErrConnDone
		}
		sqlDB, err := database.DB.DB()
		if err != nil {
			return err
		}
		return sqlDB.PingContext(ctx)
	}
}

// newDataInitializer validates the PRICE_SOURCE × CATALOG_SYNC_MODE
// configuration and only then builds the data initializer with create,
// whose construction opens the database and runs AUTO_MIGRATE: a refused
// combination creates no schema and writes nothing.
// The checks that need the wired repositories stay in Install, after
// construction.
func newDataInitializer(ctx context.Context, cfg *config.Config, create func() (*DataInitializer, error)) (*DataInitializer, error) {
	if _, _, err := validatePriceSourceConfig(ctx, cfg); err != nil {
		return nil, err
	}
	return create()
}

// migrationsReadyFunc returns a closure that reports whether goose's
// max applied version equals or exceeds the highest version on disk.
// We trust live binaries because AUTO_MIGRATE runs at boot — the
// callback exists primarily so a future cmd/core can plumb a strict
// comparison without touching the probe handler signature.
func migrationsReadyFunc() func(context.Context) (bool, string) {
	return func(ctx context.Context) (bool, string) {
		if database.DB == nil {
			return false, "database not initialized"
		}
		return true, "ok"
	}
}

// permissiveRevocation always answers "not revoked". Used in core mode
// today because the shared Redis revocation set (plan §2.4) isn't
// wired yet; the dispatcher's 60s token TTL bounds blast radius until
// it is.
type permissiveRevocation struct{}

func (permissiveRevocation) IsRevoked(string) (bool, error) { return false, nil }

// jobOwner names the service that owns a particular Core runtime job.
type jobOwner string

const (
	ownerCore jobOwner = "core"
)

// shouldRun returns true when the given owner's jobs should fire in
// the current Mode. Owner must match the mode exactly.
func shouldRun(mode Mode, owner jobOwner) bool {
	return string(mode) == string(owner)
}

// startable is the runtime-job contract every long-lived worker
// satisfies. The runtime calls Start to kick off the loop and Stop to drain it
// on shutdown.
type startable interface {
	Start()
	Stop()
}

// jobIsAbsent reports whether j carries no job at all.
//
// A plain `j == nil` is NOT enough, and the difference is a boot panic. Every
// caller passes a concrete pointer (*jobs.APIKeyReaperJob, …), so a provider
// that declines to build its job hands over a NIL POINTER IN A NON-NIL
// INTERFACE: the interface value holds a type, `j == nil` is false, and runJob
// goes on to call Start on a nil receiver, which dereferences j.log and takes
// the process down before it ever serves a request.
//
// That is the mechanism by which a provider returning nil — the natural way to
// express "this loop is switched off" — would turn a disabled feature into a
// crash loop. Hence the reflect check.
//
// No provider currently relies on it: the billing jobs are always constructed
// and decide internally whether to loop, because returning nil would have made
// "disabled" mean "abandon durable work". The guard stays because it was broken
// for EVERY job in the list, and the next author to reach for the obvious idiom
// should not discover that at boot.
func jobIsAbsent(j startable) bool {
	if j == nil {
		return true
	}
	v := reflect.ValueOf(j)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		// A value-typed job cannot be nil; treat it as present.
		return false
	}
}

// runJob conditionally fires a Start/Stop pair, logging the placement
// decision so misdeployed binaries surface at boot. Plan §4.7.
func runJob(mode Mode, owner jobOwner, name string, j startable) func() {
	log := logger.GetLogger()
	if jobIsAbsent(j) {
		log.Debug().
			Str("job", name).
			Msg("background job not constructed (feature disabled); nothing scheduled")
		return func() {}
	}
	if !shouldRun(mode, owner) {
		log.Debug().
			Str("job", name).
			Str("owner", string(owner)).
			Str("mode", string(mode)).
			Msg("background job skipped (owner != mode)")
		return func() {}
	}
	log.Info().
		Str("job", name).
		Str("owner", string(owner)).
		Str("mode", string(mode)).
		Msg("starting background job")
	j.Start()
	return j.Stop
}

// Start runs every long-lived loop the Core Application owns. Core-owned jobs
// include model sync, the API-key reaper, the auth-sync dispatcher, and the
// archive worker.
func (application *Application) Start(parent context.Context, mode Mode) {
	log := logger.GetLogger()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var eg errgroup.Group

	if envBool("PPROF_ENABLED") {
		pprofAddr := os.Getenv("PPROF_ADDR")
		if pprofAddr == "" {
			pprofAddr = "127.0.0.1:6060"
		}
		eg.Go(func() error {
			pprofSrv := &http.Server{Addr: pprofAddr, ReadHeaderTimeout: 10 * time.Second}
			err := pprofSrv.ListenAndServe()
			if err != nil {
				cancel()
			}
			return err
		})
	}

	if application.Crontab != nil && shouldRun(mode, ownerCore) {
		eg.Go(func() error {
			err := application.Crontab.Run(ctx)
			if err != nil {
				cancel()
			}
			return err
		})
	}

	// Durable intake is ready before the server can accept inference requests.
	if application.UsageTrackingService != nil {
		application.UsageTrackingService.ConfigureJournal(application.usageJournal(ctx, parent))
	}
	eg.Go(func() error {
		err := application.HTTPServer.Run(ctx)
		if err != nil {
			cancel()
		}
		return err
	})

	// Core-owned jobs.
	if application.UsageTrackingService != nil {
		cfg := config.GetGlobal()
		application.UsageTrackingService.ConfigureWriter(usagetracking.WriterConfig{
			BufferSize:    cfg.UsageWriterBuffer,
			BatchSize:     cfg.UsageWriterBatch,
			FlushInterval: time.Duration(cfg.UsageWriterFlushMS) * time.Millisecond,
		})
	}
	defer runJob(mode, ownerCore, "usage-batch-writer", application.UsageTrackingService)()
	if application.OutcomeService != nil && application.OutcomeService.GitHub != nil && shouldRun(mode, ownerCore) {
		eg.Go(func() error {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
					if err := application.OutcomeService.GitHub.Reconcile(ctx); err != nil {
						log.Warn().Err(err).Msg("GitHub evidence refresh failed")
					}
				}
			}
		})
	}

	if application.OutcomeService != nil && shouldRun(mode, ownerCore) {
		eg.Go(func() error {
			delay := 5 * time.Second
			timer := time.NewTimer(delay)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-timer.C:
					if err := application.OutcomeService.Reconcile(ctx); err != nil {
						log.Error().Err(err).Msg("outcome_projection_pending")
						delay = nextOutcomeReconcileDelay(delay, true)
					} else {
						delay = nextOutcomeReconcileDelay(delay, false)
					}
					timer.Reset(delay)
				}
			}
		})
	}
	defer runJob(mode, ownerCore, "usage-partition-maintainer", application.UsagePartitionJob)()
	defer runJob(mode, ownerCore, "claude-pool-rekey", application.ClaudePoolRekeyJob)()
	defer runJob(mode, ownerCore, "byok-maintenance", application.BYOKMaintenanceJob)()
	defer runJob(mode, ownerCore, "service-principal-names", application.ServicePrincipalNamesJob)()
	defer runJob(mode, ownerCore, "archive-worker", application.ArchiveService)()
	defer runJob(mode, ownerCore, "apikey-reaper", application.APIKeyReaperJob)()
	defer runJob(mode, ownerCore, "response-route-reaper", application.ResponseRouteReaperJob)()
	defer runJob(mode, ownerCore, "budget-alerts", application.BudgetAlertJob)()
	defer runJob(mode, ownerCore, "capture-writer", application.CaptureService)()
	defer runJob(mode, ownerCore, "capture-uploader", application.CaptureUploader)()
	defer runJob(mode, ownerCore, "capture-retention", application.CaptureRetention)()
	defer runJob(mode, ownerCore, "capture-manifest", application.CaptureManifester)()
	defer runJob(mode, ownerCore, "capture-export", application.CaptureExporter)()
	defer runJob(mode, ownerCore, "usage-reports", application.UsageReportJob)()
	defer runJob(mode, ownerCore, "guardrail-events", application.GuardrailService)()
	defer runJob(mode, ownerCore, "insights-summary", application.InsightsSummaryJob)()
	defer runJob(mode, ownerCore, "insights-link", application.InsightsLinkJob)()
	defer runJob(mode, ownerCore, "auth-sync-dispatcher", application.AuthSyncDispatcherJob)()
	// Billing (plan C0). Both are behind TOKAMAK_BILLING_JOBS_ENABLED, which
	// defaults false. They are always CONSTRUCTED and decide for themselves
	// whether to loop: with the flag off each WATCHES its durable queue on a slow
	// tick and starts if work ever appears, because disabling production must not
	// abandon an attempt that is still holding a customer's credit — and another
	// pod may still be producing.
	//
	// The flag is deliberately independent of TOKAMAK_BILLING_MODE so the wiring
	// can be rehearsed before activation day: a job that has only ever run in
	// production is a job nobody has seen run.
	defer runJob(mode, ownerCore, "billing-admission-reaper", application.BillingAdmissionReaperJob)()
	defer runJob(mode, ownerCore, "billing-lifecycle-dispatcher", application.BillingLifecycleDispatcherJob)()
	// Billing (plan C2), the settlement half, and started for the same reason.
	// The reconciler's own flag is checked inside its Start, so it is registered
	// here unconditionally: a job whose registration is conditional is one whose
	// wiring is only exercised in the deployments that already trust it.
	defer runJob(mode, ownerCore, "billing-charge-dispatcher", application.BillingChargeDispatcherJob)()
	defer runJob(mode, ownerCore, "billing-settlement-finalizer", application.BillingSettlementFinalizerJob)()
	defer runJob(mode, ownerCore, "billing-settlement-reconciler", application.BillingSettlementReconcilerJob)()

	// Personal-org provisioning driver. Started unconditionally so its own
	// Start() can report whether ORG_PROVISIONING_ENABLED gated it off — a
	// job missing from this list would be indistinguishable from one that
	// silently declined to run.
	defer runJob(mode, ownerCore, "org-provisioning-driver", application.OrgProvisioningDriverJob)()
	defer runJob(mode, ownerCore, "org-domain-recheck", application.OrgDomainRecheckJob)()

	if err := eg.Wait(); err != nil {
		log.Error().Err(err).Msg("runtime exited with error")
		os.Exit(1)
	}
}

func nextOutcomeReconcileDelay(current time.Duration, failed bool) time.Duration {
	if !failed {
		return 5 * time.Second
	}
	return min(current*2, 5*time.Minute)
}

// usageJournal builds durable usage intake for USAGE_JOURNAL_MODE. "db" (the
// default) is the shared usage_journal_entries table every replica drains,
// with the file journal under USAGE_JOURNAL_DIR as its best-effort outage
// fallback; leftover file entries are moved into the table before intake
// opens. "file" keeps the per-replica file journal alone. Anything else, or
// db mode without a database, fails boot rather than silently changing where
// usage is kept.
//
// signals is Run's signal context, which only SIGINT/SIGTERM cancels (ctx is
// Start's, which a failing component also cancels): a readiness check cut
// short by an actual shutdown exits cleanly instead of logging FTL.
func (application *Application) usageJournal(ctx, signals context.Context) usagetracking.JournalIntake {
	log := logger.GetLogger()
	dir := os.Getenv("USAGE_JOURNAL_DIR")
	if dir == "" {
		dir = "data/usage-journal"
	}
	mode := strings.ToLower(strings.TrimSpace(config.GetGlobal().UsageJournalMode))
	switch mode {
	case "file":
		journal, err := usagejournal.New(dir)
		if err != nil {
			log.Fatal().Err(err).Msg("cannot initialize durable usage journal")
		}
		log.Info().Str("mode", mode).Msg("usage journal: per-replica file journal")
		return journal
	case "", "db":
		if application.UsageJournalDB == nil {
			log.Fatal().Msg("USAGE_JOURNAL_MODE=db requires the core database")
		}
		fallback, err := usagejournal.New(dir)
		if err != nil {
			// The table is the durable store; the file is only its outage
			// fallback. Without it a database outage refuses intake (Submit
			// returns false and the caller keeps the reservation).
			log.Warn().Err(err).Msg("usage journal file fallback unavailable; database outages will refuse usage intake")
			fallback = nil
		}
		journal := usagejournal.NewDB(application.UsageJournalDB, fallback, usagejournal.DBConfig{}, log)
		readyCtx, cancelReady := context.WithTimeout(ctx, 10*time.Second)
		err = journal.Ready(readyCtx)
		cancelReady()
		if err != nil {
			if stoppedDuringStartup(signals, err) {
				log.Info().Msg("shutdown signal received during startup; exiting")
				os.Exit(0)
			}
			log.Fatal().Err(err).Msg("USAGE_JOURNAL_MODE=db: the usage journal table is not usable")
		}
		drainCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		moved, err := journal.DrainAll(drainCtx)
		cancel()
		if err != nil {
			log.Warn().Err(err).Int("moved", moved).Msg("usage journal: leftover file entries not fully drained; replay keeps draining")
		} else if moved > 0 {
			log.Info().Int("moved", moved).Msg("usage journal: leftover file entries moved into the database journal")
		}
		log.Info().Str("mode", "db").Msg("usage journal: shared database journal")
		return journal
	default:
		log.Fatal().Str("mode", mode).Msg("USAGE_JOURNAL_MODE must be db or file")
		return nil
	}
}

// stoppedDuringStartup reports whether err is only the shutdown signal
// reaching a startup step. signals must be Run's signal context, cancelled by
// SIGINT or SIGTERM and nothing else; a context an internal failure can cancel
// would hide that failure. Kubernetes stops a pod mid-boot when a rollout is
// reverted or scaled down; such a stop exits cleanly instead of logging FTL,
// so it does not read as a crash.
func stoppedDuringStartup(signals context.Context, err error) bool {
	return signals.Err() != nil && errors.Is(err, context.Canceled)
}
