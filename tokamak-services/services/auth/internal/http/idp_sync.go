package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/idpsync"
	"tokamak/auth/internal/infrastructure/keycloakdir"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/serviceruntime"
)

// IdPSyncConfig is the IdP lifecycle sync's slice of the auth Config.
type IdPSyncConfig struct {
	// Enabled (IDP_SYNC_ENABLED, default false) starts the periodic sync.
	// It requires the Keycloak settings and service client that password
	// sign-in uses, KEYCLOAK_ISSUER and the auth database; boot fails when
	// it is on without them.
	Enabled bool
	// Interval (IDP_SYNC_INTERVAL, default 5m, minimum 30s) between runs.
	Interval time.Duration
	// BatchSize (IDP_SYNC_BATCH_SIZE, default 100) is the candidate page size.
	BatchSize int
	// RequestsPerSecond (IDP_SYNC_REQUESTS_PER_SECOND, default 20; 0 =
	// unthrottled) caps Keycloak admin reads.
	RequestsPerSecond int
	// MaxSuspensionsPerRun (IDP_SYNC_MAX_SUSPENSIONS_PER_RUN, default 25; 0
	// = no absolute cap) and MaxSuspensionPercent
	// (IDP_SYNC_MAX_SUSPENSION_PERCENT, default 10; 0 = off) form the
	// mass-suspension guard.
	MaxSuspensionsPerRun int
	MaxSuspensionPercent int
	// RunTimeout (IDP_SYNC_RUN_TIMEOUT, default 2h) bounds one sweep. A run
	// reads every candidate before it writes anything, so the budget must
	// cover candidates / IDP_SYNC_REQUESTS_PER_SECOND: 2h at the default 20/s
	// is 144,000 accounts. A run that hits it changes nothing and says so.
	RunTimeout time.Duration
}

const (
	defaultIdPSyncInterval = 5 * time.Minute
	minIdPSyncInterval     = 30 * time.Second
	// idpSyncFirstRunDelay lets a fresh replica finish booting (and a
	// rolling deploy settle) before the first pass.
	idpSyncFirstRunDelay     = 20 * time.Second
	defaultIdPSyncRunTimeout = 2 * time.Hour
)

func loadIdPSyncConfig() IdPSyncConfig {
	return IdPSyncConfig{
		Enabled:              serviceruntime.BoolEnv("IDP_SYNC_ENABLED"),
		Interval:             durationEnv("IDP_SYNC_INTERVAL", defaultIdPSyncInterval),
		BatchSize:            serviceruntime.IntEnv("IDP_SYNC_BATCH_SIZE", 100),
		RequestsPerSecond:    serviceruntime.IntEnv("IDP_SYNC_REQUESTS_PER_SECOND", 20),
		MaxSuspensionsPerRun: serviceruntime.IntEnv("IDP_SYNC_MAX_SUSPENSIONS_PER_RUN", 25),
		MaxSuspensionPercent: serviceruntime.IntEnv("IDP_SYNC_MAX_SUSPENSION_PERCENT", 10),
		RunTimeout:           durationEnv("IDP_SYNC_RUN_TIMEOUT", defaultIdPSyncRunTimeout),
	}
}

// newIdPSyncService builds the sync when it is switched on. A switch that is
// on while a dependency is missing stops boot, as the sign-in switches do: a
// deployment that believes directory disables are enforced and silently does
// not enforce them is the failure this feature exists to remove.
func newIdPSyncService(cfg Config, store *authpostgres.Store, dir *keycloakdir.Directory, dirReason string) *application.IdPSyncService {
	if !cfg.IdPSync.Enabled {
		return nil
	}
	switch {
	case store == nil:
		log.Fatal().Msg("IDP_SYNC_ENABLED requires the auth database")
	case dir == nil:
		log.Fatal().Str("reason", dirReason).Msg("IDP_SYNC_ENABLED requires KEYCLOAK_ENABLED, KEYCLOAK_BASE_URL, KEYCLOAK_REALM, KEYCLOAK_CLIENT_ID and the service client (view-users)")
	}
	svc, err := application.NewIdPSyncService(store, dir, application.IdPSyncConfig{
		Issuer:               cfg.KeycloakIssuer,
		BatchSize:            cfg.IdPSync.BatchSize,
		RequestsPerSecond:    cfg.IdPSync.RequestsPerSecond,
		MaxSuspensionsPerRun: cfg.IdPSync.MaxSuspensionsPerRun,
		MaxSuspensionPercent: cfg.IdPSync.MaxSuspensionPercent,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("IDP_SYNC_ENABLED: invalid configuration")
	}
	svc.SetObserver(idpSyncMetrics.observe)
	log.Info().Str("issuer", cfg.KeycloakIssuer).Dur("interval", cfg.IdPSync.Interval).
		Int("batch_size", svc.Config().BatchSize).Int("requests_per_second", cfg.IdPSync.RequestsPerSecond).
		Int("max_suspensions_per_run", cfg.IdPSync.MaxSuspensionsPerRun).Int("max_suspension_percent", cfg.IdPSync.MaxSuspensionPercent).
		Msg("idp lifecycle sync enabled")
	return svc
}

// startIdPSync runs the sync on its interval until ctx ends. Every replica
// ticks; the advisory lock lets one of them work.
func startIdPSync(parent context.Context, svc *application.IdPSyncService, interval, runTimeout time.Duration) {
	if svc == nil {
		return
	}
	if interval < minIdPSyncInterval {
		log.Warn().Dur("configured", interval).Dur("using", minIdPSyncInterval).Msg("IDP_SYNC_INTERVAL below the minimum")
		interval = minIdPSyncInterval
	}
	go func() {
		wait := idpSyncFirstRunDelay
		for {
			timer := time.NewTimer(wait)
			select {
			case <-parent.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			wait = interval
			ctx, cancel := context.WithTimeout(parent, runTimeoutOrDefault(runTimeout))
			if _, err := svc.Run(ctx, idpsync.TriggerSchedule, false); err != nil {
				idpSyncMetrics.runs.WithLabelValues("error").Inc()
				log.Warn().Err(err).Msg("idp lifecycle sync could not run")
			}
			cancel()
		}
	}()
}

// ── metrics ─────────────────────────────────────────────────────────────

type idpSyncCollectors struct {
	runs        *prometheus.CounterVec
	users       *prometheus.CounterVec
	lastRun     *prometheus.GaugeVec
	lastSuccess prometheus.Gauge
	suspended   prometheus.Gauge
}

var idpSyncMetrics = func() *idpSyncCollectors {
	m := &idpSyncCollectors{
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_auth_idp_sync_runs_total",
			Help: "IdP lifecycle sync runs by outcome (completed, directory_unavailable, guard_tripped, failed, error).",
		}, []string{"outcome"}),
		users: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_auth_idp_sync_users_total",
			Help: "Users the IdP lifecycle sync checked, suspended, restored, or failed on.",
		}, []string{"result"}),
		lastRun: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tokamak_auth_idp_sync_last_run_timestamp_seconds",
			Help: "Finish time of the latest IdP lifecycle sync run on this replica, by outcome.",
		}, []string{"outcome"}),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_auth_idp_sync_last_success_timestamp_seconds",
			Help: "Finish time of the latest completed IdP lifecycle sync run on this replica.",
		}),
		suspended: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_auth_idp_sync_planned_suspensions",
			Help: "Suspensions the latest IdP lifecycle sync run planned (withheld when the guard tripped).",
		}),
	}
	serviceruntime.RegisterMetrics(m.runs, m.users, m.lastRun, m.lastSuccess, m.suspended)
	return m
}()

func (m *idpSyncCollectors) observe(r idpsync.Report) {
	m.runs.WithLabelValues(string(r.Outcome)).Inc()
	m.users.WithLabelValues("checked").Add(float64(r.Checked))
	m.users.WithLabelValues("suspended").Add(float64(r.Suspended))
	m.users.WithLabelValues("restored").Add(float64(r.Restored))
	m.users.WithLabelValues("error").Add(float64(r.Errors))
	finished := float64(r.FinishedAt.Unix())
	m.lastRun.WithLabelValues(string(r.Outcome)).Set(finished)
	m.suspended.Set(float64(r.PlannedSuspensions))
	if r.Outcome == idpsync.OutcomeCompleted {
		m.lastSuccess.Set(finished)
	}
}

// ── internal routes ─────────────────────────────────────────────────────

// handleIdPSyncRoutes serves the operator surface, service-token gated with
// the same audience as the user-admin routes:
//
//	GET  /api/auth/internal/idp-sync/status   settings, recent runs, users the sync holds suspended
//	POST /api/auth/internal/idp-sync/run      run now; {"allow_mass_suspension": true} overrides the guard once
func handleIdPSyncRoutes(c *gin.Context, svc *application.IdPSyncService, cfg IdPSyncConfig, store *authpostgres.Store, serviceTokens *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	switch path {
	case "/api/auth/internal/idp-sync/status", "/auth/internal/idp-sync/status":
		if c.Request.Method != http.MethodGet {
			return false
		}
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		handleIdPSyncStatus(c, svc, cfg, store)
		return true
	case "/api/auth/internal/idp-sync/run", "/auth/internal/idp-sync/run":
		if c.Request.Method != http.MethodPost {
			return false
		}
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		handleIdPSyncRun(c, svc, cfg.RunTimeout)
		return true
	}
	return false
}

type idpSyncStatusResponse struct {
	Enabled              bool                            `json:"enabled"`
	Issuer               string                          `json:"issuer,omitempty"`
	IntervalSeconds      int64                           `json:"interval_seconds,omitempty"`
	BatchSize            int                             `json:"batch_size,omitempty"`
	RequestsPerSecond    int                             `json:"requests_per_second,omitempty"`
	MaxSuspensionsPerRun int                             `json:"max_suspensions_per_run,omitempty"`
	MaxSuspensionPercent int                             `json:"max_suspension_percent,omitempty"`
	RunTimeoutSeconds    int64                           `json:"run_timeout_seconds,omitempty"`
	Runs                 []authpostgres.IdPSyncRun       `json:"runs"`
	SuspendedUsers       []authpostgres.IdPSuspendedUser `json:"suspended_users"`
	SuspendedTotal       int                             `json:"suspended_total"`
}

func handleIdPSyncStatus(c *gin.Context, svc *application.IdPSyncService, cfg IdPSyncConfig, store *authpostgres.Store) {
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return
	}
	ctx := c.Request.Context()
	out := idpSyncStatusResponse{Enabled: svc != nil, Runs: []authpostgres.IdPSyncRun{}, SuspendedUsers: []authpostgres.IdPSuspendedUser{}}
	if svc != nil {
		eff := svc.Config()
		out.Issuer = eff.Issuer
		out.IntervalSeconds = int64(max(cfg.Interval, minIdPSyncInterval) / time.Second)
		out.BatchSize = eff.BatchSize
		out.RequestsPerSecond = eff.RequestsPerSecond
		out.MaxSuspensionsPerRun = eff.MaxSuspensionsPerRun
		out.MaxSuspensionPercent = eff.MaxSuspensionPercent
		out.RunTimeoutSeconds = int64(runTimeoutOrDefault(cfg.RunTimeout) / time.Second)
	}
	runs, err := store.RecentIdPSyncRuns(ctx, 20)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read idp sync runs"})
		return
	}
	users, total, err := store.IdPSuspendedUsers(ctx, 200)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read idp suspended users"})
		return
	}
	if runs != nil {
		out.Runs = runs
	}
	if users != nil {
		out.SuspendedUsers = users
	}
	out.SuspendedTotal = total
	c.JSON(http.StatusOK, out)
}

type idpSyncRunRequest struct {
	AllowMassSuspension bool `json:"allow_mass_suspension"`
}

func runTimeoutOrDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultIdPSyncRunTimeout
	}
	return d
}

func handleIdPSyncRun(c *gin.Context, svc *application.IdPSyncService, runTimeout time.Duration) {
	if svc == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "idp lifecycle sync is not enabled", "code": "not_enabled"})
		return
	}
	var req idpSyncRunRequest
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unreadable request body"})
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), runTimeoutOrDefault(runTimeout))
	defer cancel()
	report, err := svc.Run(ctx, idpsync.TriggerManual, req.AllowMassSuspension)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "idp lifecycle sync could not run"})
		return
	}
	if report.Outcome == idpsync.OutcomeSkipped {
		c.JSON(http.StatusConflict, gin.H{"error": "another replica is running the sync", "code": "sync_in_progress"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"run_id":              report.RunID,
		"outcome":             report.Outcome,
		"checked":             report.Checked,
		"planned_suspensions": report.PlannedSuspensions,
		"suspended":           report.Suspended,
		"restored":            report.Restored,
		"errors":              report.Errors,
		"detail":              report.Detail,
		"started_at":          report.StartedAt,
		"finished_at":         report.FinishedAt,
	})
}
