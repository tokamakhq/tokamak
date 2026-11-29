// Package platformstatus collects the evidence domain/platformstatus
// evaluates: stored environment reports, live probes of the peer services and
// the identity provider, and a few catalog counts.
package platformstatus

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"tokamak/contract/configenv"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	domain "tokamak/core/internal/domain/platformstatus"
	"tokamak/core/internal/domain/signinsettings"
	"tokamak/core/internal/infra/database/dbschema"
)

const (
	probeTimeout   = 2 * time.Second
	collectTimeout = 5 * time.Second
)

// Collector builds status snapshots and keeps the last one briefly, so the
// public endpoint cannot turn anonymous traffic into probe traffic.
type Collector struct {
	cfg         *config.Config
	db          *gorm.DB
	environment *adminconfig.Service
	signIn      signinsettings.Client
	client      *http.Client

	mu       sync.Mutex
	cached   *domain.Snapshot
	cachedAt time.Time
	now      func() time.Time
}

// NewCollector wires the collector to core's existing clients.
func NewCollector(cfg *config.Config, db *gorm.DB, environment *adminconfig.Service, signIn signinsettings.Client) *Collector {
	return &Collector{
		cfg: cfg, db: db, environment: environment, signIn: signIn, now: time.Now,
		client: &http.Client{
			Timeout:       probeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Snapshot returns a snapshot no older than maxAge. Concurrent callers wait
// for one collection rather than each starting their own.
func (c *Collector) Snapshot(ctx context.Context, maxAge time.Duration) domain.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && c.now().Sub(c.cachedAt) < maxAge {
		return *c.cached
	}
	collectContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectTimeout)
	defer cancel()
	snapshot := domain.Evaluate(c.inputs(collectContext))
	c.cached, c.cachedAt = &snapshot, c.now()
	return snapshot
}

func (c *Collector) inputs(ctx context.Context) domain.Inputs {
	in := domain.Inputs{Now: c.now().UTC(), Pairs: map[string]string{}, Probes: map[string]domain.Probe{}}
	if report := configenv.CurrentReport(); report != nil {
		in.Environment = report.Environment
	}
	var wait sync.WaitGroup
	var lock sync.Mutex
	set := func(name string, probe domain.Probe) {
		lock.Lock()
		defer lock.Unlock()
		in.Probes[name] = probe
	}
	run := func(fn func()) {
		wait.Add(1)
		go func() { defer wait.Done(); fn() }()
	}

	run(func() { set(domain.ProbeCoreDatabase, c.pingDatabase(ctx)) })
	run(func() {
		set(domain.ProbeAuthReady, c.get(ctx, joinURL(c.cfg.AuthServiceURL, "/readyz"), "no auth URL"))
	})
	run(func() {
		set(domain.ProbeBillingReady, c.get(ctx, joinURL(c.cfg.BillingURL, "/readyz"), "no billing URL configured in core"))
	})
	// Read the way runtime.run reads it: the variable that decides whether
	// core verifies gateway delegation tokens at all.
	run(func() {
		set(domain.ProbeGatewayJWKS, c.get(ctx, os.Getenv("TOKAMAK_DELEGATION_JWKS_URL"), "no delegation JWKS URL configured in core"))
	})
	run(func() {
		target := ""
		if c.cfg.KeycloakEnabled {
			target = c.cfg.KeycloakJWKSURL
		}
		set(domain.ProbeOIDCJWKS, c.get(ctx, target, "single sign-on is off in core"))
	})
	run(func() {
		if c.environment == nil {
			lock.Lock()
			defer lock.Unlock()
			in.ReportsError = "no report store"
			return
		}
		view, err := c.environment.Environment(ctx, in.Environment)
		lock.Lock()
		defer lock.Unlock()
		if err != nil {
			in.ReportsError = err.Error()
			return
		}
		in.Reports = view.Reports
		for _, check := range view.Checks {
			in.Pairs[check.Name] = check.Status
		}
	})
	run(func() {
		if state, ok := c.readSignIn(ctx); ok {
			lock.Lock()
			defer lock.Unlock()
			in.SignIn = state
		}
	})
	run(func() {
		catalog, breakers := c.counts(ctx)
		lock.Lock()
		defer lock.Unlock()
		in.Catalog, in.OpenBreakers = catalog, breakers
	})
	wait.Wait()
	return in
}

func (c *Collector) pingDatabase(ctx context.Context) domain.Probe {
	if c.db == nil {
		return domain.Probe{Skipped: true, Detail: "no database handle"}
	}
	started := time.Now()
	sqlDB, err := c.db.DB()
	if err == nil {
		probeContext, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		err = sqlDB.PingContext(probeContext)
	}
	if err != nil {
		return domain.Probe{Detail: "ping failed: " + err.Error(), LatencyMS: time.Since(started).Milliseconds()}
	}
	return domain.Probe{OK: true, LatencyMS: time.Since(started).Milliseconds()}
}

// get probes one URL: any 2xx is healthy. An empty target is a skip.
func (c *Collector) get(ctx context.Context, target, skipped string) domain.Probe {
	target = strings.TrimSpace(target)
	if target == "" || !strings.HasPrefix(target, "http") {
		return domain.Probe{Skipped: true, Detail: skipped}
	}
	probeContext, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(probeContext, http.MethodGet, target, nil) //nolint:gosec // G704: targets are operator-configured probe URLs, not request input
	if err != nil {
		return domain.Probe{Detail: "invalid URL"}
	}
	started := time.Now()
	response, err := c.client.Do(request) //nolint:gosec // G704: targets are operator-configured probe URLs, not request input
	latency := time.Since(started).Milliseconds()
	if err != nil {
		detail := "unreachable"
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			detail = fmt.Sprintf("no answer within %s", probeTimeout)
		}
		return domain.Probe{Detail: detail + " (" + hostOf(target) + ")", LatencyMS: latency}
	}
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return domain.Probe{Detail: fmt.Sprintf("HTTP %d from %s", response.StatusCode, hostOf(target)), LatencyMS: latency}
	}
	return domain.Probe{OK: true, LatencyMS: latency}
}

func (c *Collector) readSignIn(ctx context.Context) (*domain.SignIn, bool) {
	if c.signIn == nil {
		return nil, false
	}
	probeContext, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	state, err := c.signIn.Get(probeContext)
	if err != nil {
		return nil, false
	}
	switches := func(s signinsettings.Switches) map[string]bool {
		return map[string]bool{"password": s.Password, "email_code": s.EmailCode, "self_signup": s.SelfSignup}
	}
	return &domain.SignIn{Effective: switches(state.Effective), Capable: switches(state.Capable), NotConfigured: state.NotConfigured}, true
}

// counts reads the routable catalog and the open AZ-29 breakers; either is
// nil when its read fails.
func (c *Collector) counts(ctx context.Context) (*domain.CatalogCounts, *int64) {
	if c.db == nil {
		return nil, nil
	}
	db := c.db.WithContext(ctx)
	var catalog domain.CatalogCounts
	catalogErr := errors.Join(
		db.Model(&dbschema.Provider{}).Count(&catalog.Providers).Error,
		db.Model(&dbschema.Provider{}).Where("active = ?", true).Count(&catalog.ActiveProviders).Error,
		db.Model(&dbschema.ProviderModel{}).Where("active = ?", true).Count(&catalog.ActiveProviderModels).Error,
	)
	var open int64
	breakerErr := db.Model(&dbschema.BillingOverageBreaker{}).Where("cleared_at IS NULL").Count(&open).Error
	var catalogResult *domain.CatalogCounts
	if catalogErr == nil {
		catalogResult = &catalog
	}
	if breakerErr != nil {
		return catalogResult, nil
	}
	return catalogResult, &open
}

func joinURL(base, path string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	return base + path
}

func hostOf(target string) string {
	rest := target
	if index := strings.Index(rest, "://"); index >= 0 {
		rest = rest[index+3:]
	}
	if index := strings.IndexAny(rest, "/?#"); index >= 0 {
		rest = rest[:index]
	}
	if index := strings.LastIndex(rest, "@"); index >= 0 {
		rest = rest[index+1:]
	}
	return rest
}
