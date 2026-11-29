// Package httpapi is the tokamak-billing HTTP surface.
//
// Two authenticated surfaces, two different credentials:
//
//   - `/v1/billing/*` is the GATEWAY-facing one, behind AcceptGatewayJWT
//     (audience tokamak-billing, purpose billing-access). Plan §5 row B2 makes
//     `GET /v1/billing/credits` the first real route on it.
//   - `/internal/v1/*` is the CORE-facing money API of ADR-0001, behind a
//     scoped service token. It is a SECOND, SEPARATE credential from any future
//     core token — see ServiceTokenAuth for why the mono donor's shared token
//     is the thing being avoided.
//
// Both fail closed: a missing JWKS URL leaves the gateway surface unregistered,
// and a missing service token leaves the internal surface unregistered. A money
// endpoint that exists without its authenticator is worse than one that does not
// exist, because the first returns 200.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/infrastructure/airwallexgw"
	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/billing/internal/infrastructure/ledger"
	"tokamak/billing/internal/infrastructure/shedlock"
	"tokamak/billing/internal/infrastructure/stripegw"
	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/serviceauth"
	"tokamak/contract/serviceruntime"
)

const ServiceName = "tokamak-billing"

// shutdownGracePeriod bounds how long a terminating billing process waits
// for in-flight requests to finish. Billing answers admission decisions on
// the inference hot path, so an abrupt close would turn a rolling restart
// into a burst of 503s for callers whose credit authorization was already
// being written.
const shutdownGracePeriod = 15 * time.Second

type Config struct {
	HTTPPort    int
	MetricsPort int
	DBDSN       string
	DBSchema    string

	// DelegationJWKSURL is the gateway's published JWKS document. Empty
	// means billing cannot verify gateway-minted delegation JWTs, and the
	// authenticated route group is not registered at all (fail closed).
	DelegationJWKSURL string
	// DelegationAudience is the `aud` claim billing accepts. Pinned at
	// boot; a verifier without one would accept tokens minted for any
	// service.
	DelegationAudience string

	// InternalServiceTokens holds the comma-separated secrets that authenticate
	// the /internal/v1/* money API. Empty means the surface is NOT registered
	// (fail closed).
	//
	// It is a LIST so a rotation can hold the old and the new secret at once,
	// and it is a variable of its OWN so that core's future token
	// (TOKAMAK_BILLING_CORE_TOKENS, C0/C1) is a different secret that can be
	// rotated and revoked independently. See ServiceTokenAuth.
	InternalServiceTokens string

	// Status is the pair of authority-issued bounds the core-facing status route
	// publishes: how long an activation cache entry is valid, and how long a
	// status lease lives. Validated at boot for the same reason Retention is —
	// see billing.StatusPolicy.Validate.
	Status billing.StatusPolicy

	// Retention is ADR-0001 AZ-11's replay-horizon / tombstone-retention pair.
	// Validated at boot: AZ-I10 requires a tombstone_retention below the
	// replay_horizon to be REJECTED, because past that point a reaped tombstone
	// lets a delayed Authorize create a new authorization over an operation that
	// was already compensated.
	Retention billing.RetentionPolicy

	// OpsServiceTokens gates the internal ops surface (plan §5 row B3's in-PR
	// replay tooling). A THIRD credential, separate from
	// InternalServiceTokens and from core's future one: these three verbs list
	// what is broken, re-trigger an effect and declare a payment closed, which is
	// a different blast radius from the admission API and wants a different
	// secret. Unset means the surface is not registered.
	OpsServiceTokens string

	// Stripe is the deposit flow's configuration plus the Stripe adapter's. See
	// stripeConfig. A second adapter's credentials live beside it (plan §3.4);
	// which of them new purchases go to is `SelfServe.DefaultProvider`.
	Stripe stripeConfig
	// Airwallex is the second adapter's credentials (plan §3.4). Its presence
	// registers the adapter beside Stripe's; it does not move the default.
	Airwallex airwallexConfig
}

// airwallexConfig is the Airwallex adapter's configuration (plan §3.4). The
// presence rules mirror Stripe's: a credential registers the adapter, the
// deployment band must agree with the declared environment at BOOT, the
// webhook secret gates the webhook route, and the base URL is refused on the
// live band. The idempotency window has NO default: Airwallex does not
// document `request_id` retention (plan §10 Q1), so unset means unknown and a
// crashed create is parked rather than re-driven (MP-10).
type airwallexConfig struct {
	ClientID string
	APIKey   string
	// Env is `demo` or `prod`. REQUIRED with a credential; `prod` ⇔ the `live`
	// band or boot is refused (MP-8, MP-12).
	Env           string
	WebhookSecret string
	// BaseURL redirects the adapter to scripts/dev/fakeairwallex. Refused on live.
	BaseURL string
	// IdempotencyWindow is the retention this deployment ASSERTS for request_id.
	// Zero = unknown = park.
	IdempotencyWindow time.Duration
}

// Enabled reports whether any part of an Airwallex credential is configured.
// Half a credential is refused by validate, not silently ignored.
func (a airwallexConfig) Enabled() bool {
	return strings.TrimSpace(a.ClientID) != "" || strings.TrimSpace(a.APIKey) != ""
}

// validate is the Airwallex half of plan §5 B3's boot band check.
func (a airwallexConfig) validate(band stripegw.Band) error {
	if strings.TrimSpace(a.ClientID) == "" || strings.TrimSpace(a.APIKey) == "" {
		return errors.New("TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID and TOKAMAK_BILLING_AIRWALLEX_API_KEY are " +
			"configured together or not at all; half a credential cannot log in and has no other meaning")
	}
	env, err := airwallexgw.ParseEnvironment(a.Env)
	if err != nil {
		return fmt.Errorf("TOKAMAK_BILLING_AIRWALLEX_ENV must be \"demo\" or \"prod\" whenever an Airwallex "+
			"credential is configured, and it has no default: %w", err)
	}
	live := band == stripegw.BandLive
	if env == airwallexgw.EnvProd && !live {
		return errors.New("TOKAMAK_BILLING_AIRWALLEX_ENV=prod on TOKAMAK_BILLING_DEPLOYMENT_BAND=test: a production " +
			"Airwallex credential in a test deployment charges real customers; refusing to boot")
	}
	if env == airwallexgw.EnvDemo && live {
		return errors.New("TOKAMAK_BILLING_AIRWALLEX_ENV=demo on TOKAMAK_BILLING_DEPLOYMENT_BAND=live: a demo " +
			"credential in a live deployment records revenue that does not exist; refusing to boot")
	}
	if live && strings.TrimSpace(a.BaseURL) != "" {
		return errors.New("TOKAMAK_BILLING_AIRWALLEX_BASE_URL is refused on the live band: a live credential " +
			"pointed at something that is not Airwallex has no legitimate meaning")
	}
	return nil
}

// paymentsEnabled reports whether ANY payment provider credential is present —
// the gate on the whole deposit surface (plan §3.4).
func (c Config) paymentsEnabled() bool { return c.Stripe.Enabled() || c.Airwallex.Enabled() }

// configuredProviders lists the adapters this configuration would register, in
// registry order.
func (c Config) configuredProviders() []billing.ProviderName {
	var out []billing.ProviderName
	if c.Stripe.Enabled() {
		out = append(out, billing.ProviderStripe)
	}
	if c.Airwallex.Enabled() {
		out = append(out, billing.ProviderAirwallex)
	}
	return out
}

func loadAirwallexConfig() airwallexConfig {
	return airwallexConfig{
		ClientID:      serviceruntime.Env("TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID", ""),
		APIKey:        serviceruntime.Env("TOKAMAK_BILLING_AIRWALLEX_API_KEY", ""),
		Env:           serviceruntime.Env("TOKAMAK_BILLING_AIRWALLEX_ENV", ""),
		WebhookSecret: serviceruntime.Env("TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET", ""),
		BaseURL:       serviceruntime.Env("TOKAMAK_BILLING_AIRWALLEX_BASE_URL", ""),
		// No default on purpose: unknown retention parks, it never re-drives. A
		// nonzero value is an operator's written assertion (plan §10 Q1) and is
		// logged loudly at boot, because it is the one knob that turns a parked
		// ambiguous create into an automatic second present.
		IdempotencyWindow: time.Duration(serviceruntime.IntEnv("TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS", 0)) * time.Hour,
	}
}

// stripeConfig is everything the Stripe bridge and the deposit flow need.
//
// The three presence rules are load-bearing and each one is a different fail-
// closed shape:
//
//   - no SECRET KEY ⇒ the whole deposit surface is unregistered. Billing still
//     serves credits and the money API; it simply cannot sell credit.
//   - a secret key but NO DEPLOYMENT BAND, or a band that disagrees with the
//     key ⇒ REFUSED BOOT. This is plan §5 B3's boot check, and it is possible
//     here only because the key is env-provided: the donor's key lived in an
//     encrypted database column unreadable before the DB was up, so it could
//     only check per-request and a mismatched deployment booted healthy.
//   - no WEBHOOK SECRET ⇒ the webhook route is not mounted (presence gates
//     mounting), while the rest of the deposit surface still works. A webhook
//     endpoint that cannot verify a signature is not a degraded endpoint, it is
//     an open one.
type stripeConfig struct {
	SecretKey string
	// BaseURL is the local-development escape hatch, and the only one: with it a
	// stack on a developer's machine drives the whole purchase flow against
	// scripts/dev/fakestripe instead of Stripe. stripegw.New REFUSES it on the live
	// band, so setting it in production is a boot failure rather than a silent
	// redirection of real money.
	BaseURL       string
	WebhookSecret string
	Band          string

	ReturnBaseURL string
	AppReturnURL  string

	CreditLifetime     time.Duration
	RefundWindow       time.Duration
	CallbackTokenTTL   time.Duration
	CheckoutSessionTTL time.Duration
	Currency           string
	// TerminalGrace is the late-settlement window: how long the full sweep keeps
	// asking the provider about a deposit it already reported as FAILED or
	// CANCELLED. Negative disables the revisit; zero takes the 72h default.
	TerminalGrace time.Duration
	// BindingSecrets key the HMAC product binding stored in the provider's
	// metadata. A FOURTH presence rule, and a narrow one: unset means a provider
	// object that carries no id of ours is REFUSED rather than credited on the
	// strength of caller-writable metadata. The rest of the deposit surface is
	// unaffected, because every other attribution goes through our own unique
	// columns.
	BindingSecrets []string
	// ProviderIdempotencyWindow is the PROVIDER's idempotency-key retention (24h
	// at Stripe). It bounds the automatic re-drive of a crashed checkout create;
	// past it the deposit is parked for an operator instead.
	ProviderIdempotencyWindow time.Duration

	Worker deposits.WorkerConfig

	// SelfServe is P2's configuration: the publishable key, the card-entry mode,
	// the receipt mode and the auto top-up job's cadence. See selfserveconfig.go.
	SelfServe selfServeConfig
}

// Enabled reports whether a Stripe credential is configured at all.
func (s stripeConfig) Enabled() bool { return strings.TrimSpace(s.SecretKey) != "" }

func LoadConfig() Config {
	return Config{
		HTTPPort:    serviceruntime.IntEnv("HTTP_PORT", 8093),
		MetricsPort: serviceruntime.IntEnv("METRICS_PORT", 9094),
		DBDSN:       serviceruntime.Env("TOKAMAK_BILLING_DB_DSN", serviceruntime.Env("DB_POSTGRESQL_WRITE_DSN", "")),
		DBSchema:    serviceruntime.Env("TOKAMAK_BILLING_DB_SCHEMA", billingdatabase.DefaultSchema),

		DelegationJWKSURL:  serviceruntime.Env("TOKAMAK_DELEGATION_JWKS_URL", ""),
		DelegationAudience: serviceruntime.Env("TOKAMAK_BILLING_DELEGATION_AUDIENCE", contract.AudienceBilling),

		InternalServiceTokens: serviceruntime.Env("TOKAMAK_BILLING_INTERNAL_TOKENS", ""),
		OpsServiceTokens:      serviceruntime.Env("TOKAMAK_BILLING_OPS_TOKENS", ""),
		Retention:             loadRetention(),
		Status:                loadStatusPolicy(),
		Stripe:                loadStripeConfig(),
		Airwallex:             loadAirwallexConfig(),
	}.applyPaymentsSwitch()
}

// applyPaymentsSwitch makes TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER the one
// switch for payments. Unset means this deployment takes none, so every provider
// credential is dropped before validate or the deposit wiring can see it: with a
// secret store loaded whole, a key the environment happens to hold must neither
// mount the deposit surface nor refuse boot over a band that payments-off does
// not need.
func (c Config) applyPaymentsSwitch() Config {
	if strings.TrimSpace(c.Stripe.SelfServe.DefaultProvider) != "" {
		return c
	}
	c.Stripe.SecretKey, c.Stripe.WebhookSecret, c.Stripe.SelfServe.PublishableKey = "", "", ""
	c.Airwallex.ClientID, c.Airwallex.APIKey, c.Airwallex.WebhookSecret = "", "", ""
	return c
}

func loadStripeConfig() stripeConfig {
	hours := func(name string, def int) time.Duration {
		return time.Duration(serviceruntime.IntEnv(name, def)) * time.Hour
	}
	seconds := func(name string, def int) time.Duration {
		return time.Duration(serviceruntime.IntEnv(name, def)) * time.Second
	}
	return stripeConfig{
		SecretKey:     serviceruntime.Env("TOKAMAK_BILLING_STRIPE_SECRET_KEY", ""),
		WebhookSecret: serviceruntime.Env("TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET", ""),
		// No default. Guessing "test" lets a live key into a test deployment and
		// guessing "live" does the reverse, so an undeclared band with a
		// configured key is a boot failure.
		Band:    serviceruntime.Env("TOKAMAK_BILLING_DEPLOYMENT_BAND", ""),
		BaseURL: serviceruntime.Env("TOKAMAK_BILLING_STRIPE_BASE_URL", ""),

		ReturnBaseURL: serviceruntime.Env("TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL", ""),
		AppReturnURL:  serviceruntime.Env("TOKAMAK_BILLING_CHECKOUT_APP_RETURN_URL", ""),

		// 365 days of credit lifetime and a 24h unused-refund window are the
		// OpenRouter parity numbers of plan §2.3 / LG-22 R1.
		CreditLifetime:     hours("TOKAMAK_BILLING_CREDIT_LIFETIME_HOURS", 365*24),
		RefundWindow:       hours("TOKAMAK_BILLING_REFUND_WINDOW_HOURS", 24),
		CallbackTokenTTL:   hours("TOKAMAK_BILLING_CHECKOUT_CALLBACK_TTL_HOURS", 48),
		CheckoutSessionTTL: seconds("TOKAMAK_BILLING_CHECKOUT_SESSION_TTL_SECONDS", 3600),
		Currency:           serviceruntime.Env("TOKAMAK_BILLING_CURRENCY", "USD"),
		// The late-settlement window. Read in hours so a NEGATIVE value is
		// expressible: it disables the revisit, which zero must not mean, because
		// zero is what an unset variable produces.
		TerminalGrace: hours("TOKAMAK_BILLING_TERMINAL_GRACE_HOURS",
			int(billing.DefaultTerminalGrace/time.Hour)),
		BindingSecrets: csvEnv("TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS"),
		// The provider's own retention, not a tuning knob. It is configurable only
		// so a Stripe policy change does not need a release.
		ProviderIdempotencyWindow: hours("TOKAMAK_BILLING_PROVIDER_IDEMPOTENCY_WINDOW_HOURS", 24),

		Worker: deposits.WorkerConfig{
			DrainInterval:     seconds("TOKAMAK_BILLING_INBOX_DRAIN_SECONDS", 10),
			DrainLease:        seconds("TOKAMAK_BILLING_INBOX_LEASE_SECONDS", 120),
			DrainLimit:        serviceruntime.IntEnv("TOKAMAK_BILLING_INBOX_DRAIN_LIMIT", 50),
			ShortScanInterval: seconds("TOKAMAK_BILLING_SCAN_SHORT_SECONDS", 60),
			ShortScanWindow:   hours("TOKAMAK_BILLING_SCAN_SHORT_WINDOW_HOURS", 2),
			ShortScanLimit:    serviceruntime.IntEnv("TOKAMAK_BILLING_SCAN_SHORT_LIMIT", 100),
			FullSweepInterval: seconds("TOKAMAK_BILLING_SWEEP_FULL_SECONDS", 900),
			FullSweepLimit:    serviceruntime.IntEnv("TOKAMAK_BILLING_SWEEP_FULL_LIMIT", 500),
			StuckAfter:        hours("TOKAMAK_BILLING_STUCK_ALERT_HOURS", 6),
			AutoTopupInterval: seconds("TOKAMAK_BILLING_AUTOTOPUP_INTERVAL_SECONDS", 30),
		},
		SelfServe: loadSelfServeConfig(),
	}
}

// csvEnv reads a comma-separated secret list. Empty entries are dropped so a
// trailing comma — which is what a rotation half-finished by a templating tool
// leaves behind — is not a secret of length zero.
func csvEnv(name string) []string {
	raw := serviceruntime.Env(name, "")
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// loadStatusPolicy reads the two authority-issued bounds of the status surface.
//
// The DEFAULTS are chosen against core's own defaults and the relation between
// them is load-bearing, so it is written down here as well as on
// billing.StatusPolicy:
//
//	activation TTL (90s) − core's TOKAMAK_BILLING_CLOCK_SKEW (60s) == lease TTL (30s)
//
// Core refuses an activation entry whose valid_until is already inside its skew
// allowance, which puts a FLOOR under the activation TTL; core also refuses a
// lease longer than its TOKAMAK_BILLING_ACTIVATION_LEASE_TTL (30s), which puts a
// CEILING on the lease. And because core serves the lease out of the same cache
// entry, a lease that expires before the entry leaves free traffic refused for
// the remainder of the entry's life. The three constraints have exactly one
// comfortable solution and these are it.
func loadStatusPolicy() billing.StatusPolicy {
	return billing.StatusPolicy{
		ActivationTTL: secondsEnv("TOKAMAK_BILLING_ACTIVATION_TTL_SECONDS", billing.DefaultActivationTTL),
		LeaseTTL:      secondsEnv("TOKAMAK_BILLING_STATUS_LEASE_TTL_SECONDS", billing.DefaultLeaseTTL),
		// The CONSUMER's three knobs, mirrored so the boot check can compare against
		// them. They describe what core will accept rather than anything this
		// service does, and they are configurable because a deployment may tune
		// core's own values — a hard-coded mirror would refuse to boot a correct
		// deployment. Defaults are core's defaults.
		PeerClockSkew:         secondsEnv("TOKAMAK_BILLING_PEER_CLOCK_SKEW_SECONDS", billing.DefaultPeerClockSkew),
		PeerLeaseCeiling:      secondsEnv("TOKAMAK_BILLING_PEER_LEASE_CEILING_SECONDS", billing.DefaultPeerLeaseCeiling),
		PeerDeliveryAllowance: secondsEnv("TOKAMAK_BILLING_PEER_DELIVERY_ALLOWANCE_SECONDS", billing.DefaultPeerDeliveryAllowance),
	}
}

// maxWholeSeconds is the largest second count representable as a time.Duration.
const maxWholeSeconds = int64(math.MaxInt64) / int64(time.Second)

// secondsEnv reads a whole-second duration, RANGE-CHECKED before the multiply.
//
// `time.Duration(n) * time.Second` wraps silently, and the wrap is worse than a
// large value would have been: 18446744134 seconds becomes about 60.29s, which
// then satisfies every inequality StatusPolicy.Validate checks while publishing
// an entry with a couple of hundred milliseconds of headroom past the consumer's
// skew — and fractional timestamps on a wire that carries whole seconds. A
// configuration error that produces a plausible-looking working deployment is
// the one shape a boot check cannot catch afterwards, so the check is here,
// before the arithmetic that destroys the evidence.
//
// The out-of-range answer is a POISON VALUE rather than a fallback to the
// default. Falling back would boot the deployment on a number nobody configured;
// the poison is refused by Validate with the reason attached, which is the
// fail-closed direction every other unknown in this service takes.
func secondsEnv(name string, def time.Duration) time.Duration {
	raw := int64(serviceruntime.IntEnv(name, int(def/time.Second)))
	if raw > maxWholeSeconds || raw < -maxWholeSeconds {
		return billing.OutOfRangeTTL
	}
	return time.Duration(raw) * time.Second
}

// loadRetention reads AZ-11's windows. The recommended values are config, not
// contract; the INEQUALITIES between them are contract and are enforced by
// billing.RetentionPolicy.Validate at boot.
func loadRetention() billing.RetentionPolicy {
	p := billing.DefaultRetentionPolicy()
	p.ReplayHorizon = time.Duration(serviceruntime.IntEnv("TOKAMAK_BILLING_REPLAY_HORIZON_HOURS",
		int(p.ReplayHorizon/time.Hour))) * time.Hour
	p.TombstoneRetention = time.Duration(serviceruntime.IntEnv("TOKAMAK_BILLING_TOMBSTONE_RETENTION_HOURS",
		int(p.TombstoneRetention/time.Hour))) * time.Hour
	p.ClockSkew = time.Duration(serviceruntime.IntEnv("TOKAMAK_BILLING_CLOCK_SKEW_SECONDS",
		int(p.ClockSkew/time.Second))) * time.Second
	return p
}

// validate rejects a configuration billing must not boot on.
//
// Unlike tokamak-auth — which has a DB-less core-compat proxy mode and so
// treats an empty DSN as "skip migrations and carry on" — billing has no
// meaningful DB-less mode. Every future request either reads or writes
// money state, so a process with no DSN could only ever serve wrong
// answers: readiness would have nothing to check, migrations would be
// skipped, and B2's endpoints would fail per-request instead of at boot.
// Refuse to start instead.
func (c Config) validate() error {
	if strings.TrimSpace(c.DBDSN) == "" {
		return errors.New("billing db dsn is required: set TOKAMAK_BILLING_DB_DSN (or DB_POSTGRESQL_WRITE_DSN)")
	}
	// AZ-I10: the retention inequalities MUST hold at all times, including
	// immediately after a configuration change, and lowering
	// tombstone_retention below replay_horizon MUST be rejected at boot. This is
	// the boot.
	if err := c.Retention.Validate(); err != nil {
		return err
	}
	// The status bounds, for the same reason: a lease longer than its activation
	// entry is refused by every core in the fleet, so the symptom is "every free
	// request 503s in production" and the cause is one environment variable. That
	// is a boot failure, not a per-request mystery.
	if err := c.Status.Validate(); err != nil {
		return err
	}
	// Plan §5 B3's BOOT band check. Only reachable when a payment credential is
	// configured at all — a deployment with no key sells no credit and has no
	// band to disagree with. Every configured adapter is checked against the ONE
	// deployment band (MP-8): Stripe by its key prefix, Airwallex by its declared
	// environment.
	if c.paymentsEnabled() {
		band, berr := stripegw.ParseBand(c.Stripe.Band)
		if berr != nil {
			return fmt.Errorf(
				"TOKAMAK_BILLING_DEPLOYMENT_BAND must be \"test\" or \"live\" whenever a payment provider "+
					"credential is configured, and it has no default: %w", berr)
		}
		if c.Stripe.Enabled() {
			if verr := stripegw.VerifyBandAgainstKey(band, c.Stripe.SecretKey); verr != nil {
				return verr
			}
			// P2: the publishable key is handed to every browser, so its band is
			// checked at boot like the secret's. Empty is allowed and means Elements
			// mode refuses purchases 503 rather than minting intents nobody can pay.
			if pk := strings.TrimSpace(c.Stripe.SelfServe.PublishableKey); pk != "" {
				if verr := stripegw.VerifyPublishableKeyBand(band, pk); verr != nil {
					return verr
				}
			}
		}
		if c.Airwallex.Enabled() {
			if err := c.Airwallex.validate(band); err != nil {
				return err
			}
		}
	}
	if err := c.Stripe.SelfServe.validate(); err != nil {
		return err
	}
	// MP-5: whenever any payment provider is configured the default MUST be named,
	// and it must be one of them. Refused at boot, where the operator is looking.
	// Checked AFTER the band, so a mis-banded key is reported as what it is.
	if c.paymentsEnabled() {
		configured := c.configuredProviders()
		names := make([]string, 0, len(configured))
		for _, p := range configured {
			names = append(names, string(p))
		}
		def := c.Stripe.SelfServe.defaultProvider()
		if def == "" {
			return errors.New("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER is required whenever a payment " +
				"provider is configured, and it has no default: set it to one of " + strings.Join(names, ", "))
		}
		if !slices.Contains(configured, def) {
			return fmt.Errorf("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=%s names a provider that is not "+
				"configured on this deployment (configured: %s)", def, strings.Join(names, ", "))
		}
	}
	return nil
}

func Run() {
	cfg := LoadConfig()
	serviceruntime.InitOTel(ServiceName)
	stopProfiler := serviceruntime.StartPyroscope(ServiceName)
	defer stopProfiler()

	// signal.NotifyContext cancels ctx on SIGINT/SIGTERM, which both stops
	// the background listeners below and releases the HTTP server into its
	// drain window.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdownTracing := serviceruntime.StartTracing(ctx, ServiceName)
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = shutdownTracing(sctx)
	}()
	serviceruntime.StartMetricsListener(ctx, ServiceName, cfg.MetricsPort)

	// Fail closed on configuration before anything else touches state.
	if err := cfg.validate(); err != nil {
		log.Fatal().Err(err).Msg("invalid billing configuration")
	}

	// Migrations always run on boot — same contract as tokamak-auth. The
	// runner is idempotent (tracked in <schema>.schema_migrations); a
	// separate opt-in flag would let a deployment run a binary newer than
	// the schema it queries, which for financial state is unacceptable.
	if err := billingdatabase.RunMigrations(ctx, billingdatabase.Config{DSN: cfg.DBDSN, Schema: cfg.DBSchema}); err != nil {
		log.Fatal().Err(err).Msg("run billing migrations")
	}

	store, err := ledger.Open(ctx, ledger.Config{
		DSN:       cfg.DBDSN,
		Schema:    cfg.DBSchema,
		Retention: cfg.Retention,
		MaxConns:  int32(serviceruntime.IntEnv("TOKAMAK_BILLING_DB_MAX_CONNS", 16)), //nolint:gosec // G115: operator-set pool size from the environment, far below int32 range
	})
	if err != nil {
		log.Fatal().Err(err).Msg("open billing ledger store")
	}
	defer store.Close()

	// The org-lifecycle consumer, wired with a stub source. A0 Q5/Q13 are
	// unratified and BS-18 records that core emits no org.deleted / org.merged
	// facts today, so the handler exists and is exercised while the source
	// produces nothing — and says so, loudly, once, because a silent stub is
	// indistinguishable from a working outbox with no traffic. Swapping the stub
	// for the real outbox reader is the only change this needs when Q5 lands.
	// The org-lifecycle consumer. The source is the PUSH route — core's
	// billing_lifecycle_outbox dispatcher POSTs to
	// /internal/v1/subjects/lifecycle, which this service now answers.
	//
	// This call drains nothing (there is nothing to poll) and exists for its log
	// line: "the outbox is quiet" and "billing is not wired to an outbox at all"
	// look identical in a metric and are not the same incident. It was
	// NoopLifecycleSource until the ingest route landed, and leaving that stub
	// wired would now warn that subject states cannot advance while they can.
	if _, err := billing.DrainLifecycle(ctx, billing.PushLifecycleSource{},
		billing.StoreLifecycleHandler{Store: store}); err != nil {
		log.Error().Err(err).Msg("drain billing org-lifecycle events")
	}

	// B3's deposit flow, or nothing. buildDeposits returns (nil, nil) when no
	// Stripe credential is configured, in which case billing still serves
	// credits and the money API and simply cannot sell credit.
	dep, err := buildDeposits(ctx, cfg, store)
	if err != nil {
		log.Fatal().Err(err).Msg("build billing deposit flow")
	}
	if dep != nil {
		// The background workers start BEFORE the listener, so a replica that
		// takes traffic is a replica already draining its inbox. The other order
		// would open a window where webhooks are accepted and nothing consumes
		// them, which is the one failure mode the store-and-drain split cannot
		// self-heal from quickly.
		dep.worker.Run(ctx)
	}

	router, err := NewRouterWithDeposits(ctx, cfg, store, dep)
	if err != nil {
		log.Fatal().Err(err).Msg("build billing router")
	}
	log.Info().
		Int("http_port", cfg.HTTPPort).
		Int("metrics_port", cfg.MetricsPort).
		Str("db_schema", cfg.DBSchema).
		Str("delegation_audience", cfg.DelegationAudience).
		Dur("replay_horizon", cfg.Retention.ReplayHorizon).
		Dur("tombstone_retention", cfg.Retention.TombstoneRetention).
		// Logged because the pair is what a core replica's admission behaviour
		// depends on, and a mismatch with core's own skew and lease ceiling is
		// otherwise only visible as "free requests 503 intermittently".
		Dur("activation_ttl", cfg.Status.ActivationTTL).
		Dur("status_lease_ttl", cfg.Status.LeaseTTL).
		Msg("tokamak-billing starting")
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf(":%d", cfg.HTTPPort))
	if err != nil {
		log.Fatal().Err(err).Int("http_port", cfg.HTTPPort).Msg("tokamak-billing listen")
	}
	if err := serve(ctx, router, listener); err != nil {
		log.Fatal().Err(err).Msg("tokamak-billing stopped")
	}
	log.Info().Msg("tokamak-billing stopped")
}

// serve serves on listener until ctx is cancelled, then drains in-flight
// requests within shutdownGracePeriod. It takes the listener rather than a
// port so tests can bind an ephemeral one without racing on port reuse.
func serve(ctx context.Context, handler http.Handler, listener net.Listener) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	errs := make(chan error, 1)
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	log.Info().Dur("grace", shutdownGracePeriod).Msg("tokamak-billing draining")
	sctx, scancel := context.WithTimeout(context.Background(), shutdownGracePeriod)
	defer scancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	return <-errs
}

// The credits surface publishes the active fee schedule's bounds, and it finds
// that capability on the store by interface. This is the compile-time half of
// that: the production store MUST answer it, and a refactor that dropped the
// method would otherwise show up as a missing JSON field in production rather
// than as a build failure here.
var _ FeeScheduleSource = (*ledger.Store)(nil)

// NewRouter builds the billing service router. ctx bounds the lifecycle of
// anything long-lived it starts (today: the eager JWKS refresh).
//
// `store` may be nil, in which case NEITHER money surface is registered. That is
// what makes the auth-chain tests runnable with no database while keeping the
// production path honest: a nil store cannot answer a money question, so
// mounting a route over it would produce a 500 where a 404 is the truth.
func NewRouter(ctx context.Context, cfg Config, store billing.Store) (*gin.Engine, error) {
	return NewRouterWithDeposits(ctx, cfg, store, nil)
}

// NewRouterWithDeposits is NewRouter plus B3's deposit surface.
//
// `dep` may be nil, which is what a deployment with no Stripe credential gets:
// the deposit routes, the webhook and the ops surface are simply absent. The two
// entry points exist rather than one so the B1/B2 auth-chain tests keep calling
// a constructor that needs no provider, while the production path cannot forget
// to pass one.
func NewRouterWithDeposits(ctx context.Context, cfg Config, store billing.Store, dep *depositWiring) (*gin.Engine, error) {
	router := serviceruntime.NewRouter(ServiceName)
	// /healthz is unconditional liveness — the process is up, so an
	// orchestrator must not restart it. /readyz is the traffic gate and is
	// deliberately stricter: it fails on an unconfigured or unreachable
	// DSN, and on a configured schema whose migration ledger is missing or
	// empty, so a billing replica never accepts money traffic against a
	// schema it cannot serve.
	serviceruntime.MountHealth(router, ServiceName, func(ctx context.Context) error {
		return billingdatabase.CheckReady(ctx, billingdatabase.Config{DSN: cfg.DBDSN, Schema: cfg.DBSchema})
	})

	var api *API
	if store != nil {
		api = &API{
			Store:           store,
			SubjectResolver: &SubjectResolver{Store: store},
			SubjectKinds:    subjectKindsOf(store),
			StatusPolicy:    cfg.Status,
			// The lifecycle consumer, which was already complete and had no source.
			// StoreLifecycleHandler is what validates the subject id at the boundary
			// (BS-2) and refuses a self-merge (LG-28b), so the ingest route inherits
			// both rather than restating them.
			Lifecycle: billing.StoreLifecycleHandler{Store: store},
			Currency:  cfg.Stripe.Currency,
		}
		// The fee schedule is a row in this service's own schema, not a Stripe
		// capability, so the credits surface reads it whenever the store can
		// answer — including on a deployment with no payment credential, where
		// the bounds still describe what a purchase WOULD be validated against.
		// The assertion is logged rather than silent: a store that cannot answer
		// is a test double, and a production build reaching this branch is a
		// wiring mistake that would otherwise show up as a missing JSON field.
		if fs, ok := store.(FeeScheduleSource); ok {
			api.FeeSchedules = fs
		} else {
			log.Warn().Msg("store cannot resolve fee schedules; " +
				"/v1/billing/credits will omit its purchase bounds")
		}
		// The assertion above is a discovery, and a discovery can silently stop
		// discovering. `var _ FeeScheduleSource = (*ledger.Store)(nil)` below turns
		// "the production store answers fee schedules" into a COMPILE error if it
		// ever stops — the runtime warning only covers the case where somebody
		// wraps the store in something narrower, which is the case a compiler
		// cannot see.
	}

	// The core-facing money API. Mounted independently of the gateway surface,
	// with its own credential, because the two callers are different principals
	// with different blast radii (R12: core calls billing directly, with no
	// gateway hop).
	if err := mountInternalAPI(router, cfg, api); err != nil {
		return nil, err
	}
	if err := mountOpsAPI(router, cfg, dep); err != nil {
		return nil, err
	}

	// The webhook and the cancel callback are mounted BEFORE the gateway-JWT
	// group and OUTSIDE it (plan §4.1: "webhook/callbacks outside identity
	// group").
	//
	// Stripe has no Tokamak credential and never will: a webhook is authenticated
	// by its signature, and the browser Stripe redirects back carries no
	// Authorization header at all. Mounting them under the identity middleware
	// would make every payment notification a 401.
	//
	// The gateway mirrors this with `Public: true` entries in
	// gatewayRoutePolicies, so it forwards these paths without minting a
	// delegation JWT. Both halves are required — the gateway decides whether a
	// credential is demanded, billing decides what it verifies instead.
	mountUnauthenticatedDepositRoutes(router, dep)

	gatewayJWT, err := newGatewayJWTMiddleware(ctx, cfg, store)
	if err != nil {
		return nil, err
	}
	if gatewayJWT == nil {
		// Fail closed: without a verifier there is no way to tell a
		// gateway-minted token from an attacker's, so the authenticated
		// surface simply does not exist. Callers get 404, not an
		// unauthenticated 200.
		log.Warn().Msg("TOKAMAK_DELEGATION_JWKS_URL unset; /v1/billing routes NOT registered")
		return router, nil
	}

	billingGroup := router.Group("/v1/billing", gatewayJWT)
	// /ping is KEPT. It is the only route on this surface that needs no wallet,
	// no subject resolution and no database, which makes it the one route that
	// isolates the gateway→billing 401/403/200 auth chain from every money
	// concern. Folding its assertion into /credits would have coupled an auth
	// regression to a provisioning failure, and the two need different responses.
	billingGroup.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	// P2: the client's configuration. ALWAYS mounted — a deployment with no
	// payment credential still reports its card-entry mode, with an empty
	// publishable key and an empty providers map — so a web client has one place
	// to learn how this deployment takes cards.
	configAPI := &BillingConfigAPI{Config: cfg.Stripe.SelfServe, Currency: cfg.Stripe.Currency,
		ClientConfig: providerClientConfig(cfg)}
	if dep != nil && dep.svc != nil {
		configAPI.Providers = dep.svc.Providers()
	}
	billingGroup.GET("/config", configAPI.GetConfig)
	if api != nil {
		// Plan §4.6 / §5 row B2: the first real gateway-facing route.
		billingGroup.GET("/credits", api.GetCredits)
	} else {
		log.Warn().Msg("billing store unavailable; /v1/billing/credits NOT registered")
	}
	if dep != nil {
		// Plan §5 row B3. POST is gated on org.billing.manage by the gateway's
		// catch-all /v1/billing entry; the GET reads are org.billing.view.
		billingGroup.POST("/deposits", dep.api.PostDeposit)
		contract.NewRegistrar(billingGroup, nil, contract.ServiceBilling, nil).Register(http.MethodGet, "/deposit-quote", contract.RoutePolicy{
			AuthzKind: contract.AuthzPermission, TargetAuthzKind: contract.AuthzPermission,
			ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, Permission: "org.billing.view",
		}, dep.api.GetDepositQuote)
		billingGroup.GET("/deposits/:depositId", dep.api.GetDeposit)
		// D2: the caller-facing purchase history. Without it the only complete
		// listing was the operator one behind a service token, so a customer's
		// history could only ever be what their own browser remembered starting.
		// No gateway policy change is needed — the method-less /v1/billing GET
		// entry already gates it on org.billing.view.
		billingGroup.GET("/deposits", dep.api.GetDeposits)
		// P2: the receipt, the saved cards and the auto top-up policy. Same gate as
		// the rest of the deposit surface — a Stripe credential.
		mountSelfServeRoutes(billingGroup, dep)
	} else {
		log.Warn().Msg("no payment provider credential configured; /v1/billing/deposits NOT registered")
	}
	return router, nil
}

// mountUnauthenticatedDepositRoutes registers the routes no Tokamak credential
// can reach: the provider webhook and the two redirect legs.
//
// The webhook is gated on the SIGNING SECRET's presence. A webhook endpoint
// without a verifier is not a degraded endpoint — it is an endpoint that accepts
// forged payment notifications — so an unconfigured secret means the route does
// not exist, exactly as an unconfigured JWKS URL means the gateway surface does
// not exist.
func mountUnauthenticatedDepositRoutes(router *gin.Engine, dep *depositWiring) {
	if dep == nil {
		return
	}
	// The redirect legs are always mounted when deposits are enabled: they are
	// authenticated by a capability, not by a shared secret, so there is nothing
	// to gate on.
	//
	// They live under /v1/billing/checkout/ rather than nested inside
	// /v1/billing/deposits/<id>/ so the gateway's policy table can name them: a
	// prefix entry cannot match a path whose variable segment comes first, so the
	// nested form would have required marking the whole deposits prefix public —
	// which would also have exposed the authenticated per-deposit read.
	router.GET("/v1/billing/checkout/success/:depositId", dep.api.GetSuccessCallback)
	router.GET("/v1/billing/checkout/cancel/:depositId", dep.api.GetCancelCallback)

	// One webhook route per configured adapter WITH a signing secret (MP-12).
	// Each path is an exact public entry in the gateway's route table; a prefix
	// would make every future path under it public.
	if len(dep.webhooks) == 0 {
		log.Warn().Msg("no provider webhook secret is set; no /v1/billing/webhooks/* route is registered")
	}
	for _, wh := range dep.webhooks {
		router.POST(wh.Path(), wh.PostWebhook)
		log.Info().Str("path", wh.Path()).Msg("provider webhook registered (signature-verified, outside the identity group)")
	}
}

// providerClientConfig renders the per-provider client configuration the config
// route publishes (MP-11, plan §7): Stripe's publishable key, Airwallex's
// environment. Nothing here is secret.
func providerClientConfig(cfg Config) func(billing.PaymentProvider) map[string]any {
	return func(p billing.PaymentProvider) map[string]any {
		switch p.Name() {
		case billing.ProviderStripe:
			return map[string]any{"publishable_key": strings.TrimSpace(cfg.Stripe.SelfServe.PublishableKey)}
		case billing.ProviderAirwallex:
			// The drop-in needs the environment and nothing else; the credential
			// it uses is the per-intent / per-customer client secret. Published in
			// its CANONICAL spelling, the one the adapter parsed at boot.
			env, err := airwallexgw.ParseEnvironment(cfg.Airwallex.Env)
			if err != nil {
				return map[string]any{}
			}
			return map[string]any{"env": string(env)}
		}
		return map[string]any{}
	}
}

// mountOpsAPI registers the in-PR replay tooling behind its OWN service token.
//
// A third credential, and the reason is the one servicetoken.go already gives
// for the first split: a shared token has no revocation story. It matters more
// here because these verbs list what is broken, re-trigger an effect and declare
// a payment closed — a different blast radius from the admission API, and one an
// attacker would want more.
func mountOpsAPI(router *gin.Engine, cfg Config, dep *depositWiring) error {
	if dep == nil {
		return nil
	}
	tokens, err := ParseServiceTokens(cfg.OpsServiceTokens)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		log.Warn().Msg("TOKAMAK_BILLING_OPS_TOKENS unset; /internal/v1/ops routes NOT registered")
		return nil
	}
	ops := router.Group("/internal/v1/ops", ServiceTokenAuth(tokens, "tokamak-billing-ops"))
	ops.GET("/inbox", dep.ops.GetInbox)
	ops.POST("/inbox/:providerEventId/replay", dep.ops.PostInboxReplay)
	ops.GET("/deposits", dep.ops.GetDeposits)
	ops.POST("/deposits/:depositId/close", dep.ops.PostDepositClose)
	// The recovery verb. A close ends a deposit; this one tries to SAVE it, and
	// it is the only operator path to a payment that settled past its grace
	// window or to a deposit the machine parked.
	ops.POST("/deposits/:depositId/reconcile", dep.ops.PostDepositReconcile)
	ops.POST("/deposits/:depositId/refund", dep.ops.PostDepositRefund)
	ops.GET("/refund-orders", dep.ops.GetRefundOrders)
	// The read surface. Presence-gated like everything else here; the ledger
	// store implements it, a stand-in store need not.
	if dep.ops.Report != nil {
		ops.GET("/report", dep.ops.GetReport)
		ops.GET("/wallets", dep.ops.GetWallets)
		ops.GET("/wallets/:billingSubjectId", dep.ops.GetWallet)
		ops.GET("/fee-schedules", dep.ops.GetFeeSchedules)
	}
	// P2: the activation verb, gated on the activation port's presence.
	if dep.ops.Activation != nil {
		ops.POST("/wallets/:billingSubjectId/activation", dep.ops.PostWalletActivation)
	}
	// Plan §5.5: the operator's answer to a PARKED provider customer binding.
	if dep.ops.Customers != nil {
		ops.POST("/wallets/:billingSubjectId/provider-customers/:provider", dep.ops.PostProviderCustomerBind)
	}
	// B4a's surface. Gated on the dispute port's presence, on the same
	// presence-gates-mounting rule the rest of the service follows: a dispute
	// queue served over a store that cannot answer it would return 500s where a
	// 404 is the truth.
	if dep.ops.Disputes != nil {
		ops.GET("/disputes", dep.ops.GetDisputes)
		ops.POST("/disputes/:disputeId/close", dep.ops.PostDisputeClose)
		ops.GET("/wallets/:billingSubjectId/freeze-holds", dep.ops.GetFreezeHolds)
		ops.POST("/wallets/:billingSubjectId/freeze-override", dep.ops.PostFreezeOverride)
	} else {
		log.Warn().Msg("the billing store does not implement the dispute port; " +
			"/internal/v1/ops/disputes NOT registered")
	}
	return nil
}

// depositWiring holds everything B3 adds, so the router signature does not grow
// four parameters that are always passed together and are always all-or-nothing.
type depositWiring struct {
	svc      *deposits.Service
	worker   *deposits.Worker
	api      *DepositAPI
	ops      *OpsAPI
	webhooks []*WebhookAPI
	selfServ *SelfServeAPI
}

// buildDeposits constructs the deposit flow, or returns (nil, nil).
//
// The band has already been verified by Config.validate, and it is parsed again
// here rather than threaded through: [stripegw.New] verifies it a THIRD time
// against the key, so there is no constructible gateway that skipped the check.
// Re-deriving a checked value is cheaper than a field that could be set wrongly.
func buildDeposits(ctx context.Context, cfg Config, store *ledger.Store) (*depositWiring, error) {
	if !cfg.paymentsEnabled() {
		log.Warn().Msg("payments are off: TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER is unset or no payment " +
			"provider credential is configured (TOKAMAK_BILLING_STRIPE_SECRET_KEY, " +
			"TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID/_API_KEY); the deposit surface is disabled")
		return nil, nil
	}
	band, err := stripegw.ParseBand(cfg.Stripe.Band)
	if err != nil {
		return nil, err
	}
	// One adapter per configured credential (MP-1, MP-12). Each constructor
	// re-verifies the band against its own credential, so there is no
	// constructible adapter that skipped the check.
	var adapters []billing.PaymentProvider
	if cfg.Stripe.Enabled() {
		gw, err := stripegw.New(stripegw.Config{
			SecretKey:         cfg.Stripe.SecretKey,
			WebhookSecret:     cfg.Stripe.WebhookSecret,
			Band:              band,
			BaseURL:           cfg.Stripe.BaseURL,
			SessionTTL:        cfg.Stripe.CheckoutSessionTTL,
			IdempotencyWindow: cfg.Stripe.ProviderIdempotencyWindow,
			Now:               store.Now,
		})
		if err != nil {
			return nil, err
		}
		adapters = append(adapters, gw)
	}
	if cfg.Airwallex.Enabled() {
		env, err := airwallexgw.ParseEnvironment(cfg.Airwallex.Env)
		if err != nil {
			return nil, err
		}
		// A rejected credential refuses boot here; an UNREACHABLE Airwallex does
		// not (MP-12): the adapter registers unavailable, its purchase surface
		// answers 503, and it retries the login in the background for the life of
		// the process.
		awx, err := airwallexgw.New(airwallexgw.Config{
			ClientID:          cfg.Airwallex.ClientID,
			APIKey:            cfg.Airwallex.APIKey,
			Env:               env,
			Live:              band == stripegw.BandLive,
			BaseURL:           cfg.Airwallex.BaseURL,
			WebhookSecret:     cfg.Airwallex.WebhookSecret,
			IdempotencyWindow: cfg.Airwallex.IdempotencyWindow,
			Currency:          cfg.Stripe.Currency,
			Now:               store.Now,
			RetryContext:      ctx,
		})
		if err != nil {
			return nil, err
		}
		if cfg.Airwallex.IdempotencyWindow > 0 {
			log.Warn().Dur("window", cfg.Airwallex.IdempotencyWindow).
				Msg("TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS asserts a request_id retention Airwallex does not " +
					"document (plan §10 Q1); inside it an ambiguous create is RE-PRESENTED rather than parked")
		}
		adapters = append(adapters, awx)
	}
	// The registry (MP-1): every configured adapter, and the one new purchases go
	// to (MP-5). NewProviderRegistry refuses a default that names nobody.
	registry, err := billing.NewProviderRegistry(cfg.Stripe.SelfServe.defaultProvider(), adapters...)
	if err != nil {
		return nil, err
	}

	svc, err := deposits.New(store, registry, deposits.Config{
		ReturnBaseURL:      cfg.Stripe.ReturnBaseURL,
		AppReturnURL:       cfg.Stripe.AppReturnURL,
		CreditLifetime:     cfg.Stripe.CreditLifetime,
		RefundWindow:       cfg.Stripe.RefundWindow,
		CallbackTokenTTL:   cfg.Stripe.CallbackTokenTTL,
		CheckoutSessionTTL: cfg.Stripe.CheckoutSessionTTL,
		Currency:           cfg.Stripe.Currency,
		TerminalGrace:      cfg.Stripe.TerminalGrace,
		BindingSecrets:     cfg.Stripe.BindingSecrets,

		CardEntry: cfg.Stripe.SelfServe.CardEntry,
		// MP-11: Stripe's browser half is the publishable key; Airwallex's is the
		// environment, which the adapter cannot exist without.
		ClientConfigured: func(p billing.ProviderName) bool {
			if p == billing.ProviderStripe {
				return strings.TrimSpace(cfg.Stripe.SelfServe.PublishableKey) != ""
			}
			return true
		},
		AutoTopupMaxFailures: cfg.Stripe.SelfServe.AutoTopupMaxFailures,
	}, deposits.NewMetrics(), store.Now)
	if err != nil {
		return nil, err
	}

	lock, err := shedlock.New(store.CoordinationPool(), serviceruntime.Env("HOSTNAME", ""))
	if err != nil {
		return nil, err
	}

	w := &depositWiring{
		svc:    svc,
		worker: deposits.NewWorker(svc, lock, cfg.Stripe.Worker, store.Now),
		api: &DepositAPI{
			Service:         svc,
			Store:           store,
			SubjectResolver: &SubjectResolver{Store: store},
			Now:             store.Now,
			ReceiptMode:     cfg.Stripe.SelfServe.ReceiptMode,
			Providers:       registry,
		},
		ops: &OpsAPI{
			Store:         store,
			Disputes:      store,
			Reconciler:    svc,
			DisputeCloser: svc,
			Refunder:      svc,
			RefundReader:  store,
			Activation:    store,
			Report:        store,
			Customers:     svc,
			Now:           store.Now,
		},
		selfServ: &SelfServeAPI{
			Service:         svc,
			SubjectResolver: &SubjectResolver{Store: store},
		},
	}
	w.webhooks = webhookAPIs(svc, registry)
	log.Info().
		Str("band", string(band)).
		Bool("livemode", band == stripegw.BandLive).
		Strs("providers", providerNames(registry)).
		Str("default_provider", string(registry.DefaultName())).
		Int("webhooks_mounted", len(w.webhooks)).
		Str("currency", cfg.Stripe.Currency).
		Dur("terminal_grace", svc.TerminalGrace()).
		Bool("metadata_recovery_enabled", len(cfg.Stripe.BindingSecrets) > 0).
		Str("card_entry", string(cfg.Stripe.SelfServe.CardEntry)).
		Bool("elements_enabled", strings.TrimSpace(cfg.Stripe.SelfServe.PublishableKey) != "").
		Str("receipt_mode", string(cfg.Stripe.SelfServe.ReceiptMode)).
		Bool("auto_topup_job", svc.AutoTopupAvailable()).
		Msg("billing deposit surface enabled")
	return w, nil
}

func providerNames(registry *billing.ProviderRegistry) []string {
	var out []string
	for _, n := range registry.Names() {
		out = append(out, string(n))
	}
	return out
}

// webhookConfigured is the optional adapter surface that says a signing secret
// is present. An adapter without it, or one that answers false, gets no webhook
// route (presence gates mounting, MP-12).
type webhookConfigured interface {
	WebhookConfigured() bool
}

// webhookAPIs builds one webhook handler per adapter with a signing secret.
func webhookAPIs(svc *deposits.Service, registry *billing.ProviderRegistry) []*WebhookAPI {
	var out []*WebhookAPI
	registry.Each(func(p billing.PaymentProvider) {
		if wc, ok := p.(webhookConfigured); !ok || !wc.WebhookConfigured() {
			log.Warn().Str("provider", string(p.Name())).
				Msg("no webhook signing secret is configured for this provider; its webhook route is NOT registered")
			return
		}
		out = append(out, &WebhookAPI{Service: svc, Provider: p})
	})
	return out
}

// mountInternalAPI registers the ADR-0001 money API behind its own service
// token, or registers nothing at all.
//
// Registering nothing is the fail-closed choice B1 already made for the gateway
// surface, and it matters more here: `/internal/v1/authorizations` moves customer
// money, so an unauthenticated version of it is not a degraded service, it is an
// open one.
func mountInternalAPI(router *gin.Engine, cfg Config, api *API) error {
	tokens, err := ParseServiceTokens(cfg.InternalServiceTokens)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		log.Warn().Msg("TOKAMAK_BILLING_INTERNAL_TOKENS unset; /internal/v1 routes NOT registered")
		return nil
	}
	if api == nil {
		log.Warn().Msg("billing store unavailable; /internal/v1 routes NOT registered")
		return nil
	}
	internal := router.Group("/internal/v1", ServiceTokenAuth(tokens, "tokamak-billing-internal"))
	registerEnvironmentReport(internal)
	authorizations := internal.Group("/authorizations")
	authorizations.POST("", api.PostAuthorization)
	authorizations.GET("/:chargeEventId", api.GetAuthorization)
	authorizations.POST("/:chargeEventId/resolve", api.PostResolve)
	authorizations.POST("/:chargeEventId/cancel", api.PostCancel)
	authorizations.POST("/:chargeEventId/strand", api.PostStrand)
	internal.POST("/charges/:chargeEventId/late-evidence", api.PostLateEvidence)
	// The core-facing pre-flight read. It mounts behind the SAME middleware as the
	// rest of the surface and needs no new mechanism — only the route. It is a
	// read, but it is not a public one: the answer names an org's balance, its
	// freeze state and its enrolment, which is exactly the set of facts a
	// cluster-private surface exists to keep cluster-private.
	internal.GET("/subjects/:billingSubjectId/status", api.GetSubjectStatus)

	// The org-lifecycle INGEST (BS-16). Core's dispatcher has been POSTing here
	// since C0 and nothing answered, so every fact 404'd and stayed in core's
	// backlog — and because BS-16 is the only path that provisions a billing
	// subject, no organization ever got one through the intended path. See
	// lifecycleingest.go for why this is a push route rather than the pull reader
	// the LifecycleSource interface anticipated.
	internal.POST("/subjects/lifecycle", api.PostSubjectLifecycle)
	return nil
}

// newGatewayJWTMiddleware builds the AcceptGatewayJWT verifier pinned to
// billing's audience and purpose. It returns (nil, nil) when no JWKS URL
// is configured — the caller treats that as "do not expose the
// authenticated surface".
func newGatewayJWTMiddleware(ctx context.Context, cfg Config, store billing.Store) (gin.HandlerFunc, error) {
	jwksURL := strings.TrimSpace(cfg.DelegationJWKSURL)
	if jwksURL == "" {
		return nil, nil
	}
	audience := strings.TrimSpace(cfg.DelegationAudience)
	if audience == "" {
		return nil, errors.New("billing delegation audience is required")
	}
	keys, err := serviceauth.NewJWKSClient(jwksURL, 5*time.Minute, nil)
	if err != nil {
		return nil, fmt.Errorf("build billing JWKS client: %w", err)
	}
	// Eager refresh so the first inbound request doesn't pay the
	// round-trip. A failure here is non-fatal: the gateway may still be
	// starting, and PublicKey retries on demand.
	if err := keys.Refresh(ctx); err != nil {
		log.Warn().Err(err).Str("url", jwksURL).Msg("initial JWKS refresh failed; will retry on demand")
	}
	revocation, err := newRevocationChecker(ctx, store)
	if err != nil {
		return nil, err
	}
	return serviceauth.AcceptGatewayJWT(serviceauth.AcceptGatewayJWTConfig{
		AcceptedAudience: audience,
		AllowedPurposes:  []string{contract.PurposeBillingAccess},
		PublicKeys:       keys,
		Revocation:       revocation,
		LogPrefix:        "[billing/gateway-jwt]",
	}), nil
}

// RevocationSource is the one capability the delegation verifier needs from the
// store: the set of revoked jtis that could still verify. Declared here, next
// to its consumer, and satisfied by *ledger.Store — the same shape
// FeeScheduleSource uses, and for the same reason: billing.Store is the money
// interface and this is not a money question.
type RevocationSource interface {
	LiveDelegationRevocations(ctx context.Context) ([]string, error)
}

// newRevocationChecker builds the delegation revocation checker billing
// verifies inbound gateway JWTs against.
//
// It replaces RequireRevocationOrAllowPermissive(nil), which had exactly two
// outcomes: the permissive stub when TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1,
// and a refusal to boot otherwise. Since production configuration forbids that
// value (configenv.validateProduction), billing could not be deployed to
// production at all without disabling a fail-closed check.
//
// Now:
//
//   - the dev/CI opt-in still selects the permissive stub, explicitly and
//     loudly, and production still rejects the value that reaches it;
//   - otherwise the checker is a snapshot over billing's OWN
//     delegation_revocations table. Billing keeps its own copy rather than
//     reading core's: the two services own separate schemas by contract, and a
//     money service reaching into another service's tables to answer an
//     authentication question couples them in exactly the direction the split
//     exists to prevent.
//
// A store that cannot answer the query is a refusal, not a downgrade. The
// caller treats an error here as "do not register the authenticated surface",
// which is the same fail-closed posture a missing JWKS URL gets.
//
// HONEST SCOPE: nothing publishes a delegation revocation yet, so the set is
// empty. What this buys is a checker that is real and fails closed on an
// unreadable set, rather than a stub that always answered "fine".
func newRevocationChecker(ctx context.Context, store billing.Store) (pkgdelegation.RevocationChecker, error) {
	if serviceruntime.Env("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "") == "1" {
		log.Warn().Msg("permissive revocation checker selected (TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1); dev/CI only")
		return serviceauth.PermissiveRevocation{}, nil
	}
	src, ok := store.(RevocationSource)
	if !ok {
		return nil, errors.New("billing store cannot read delegation revocations; " +
			"set TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1 for dev/CI, which production rejects")
	}
	checker, err := serviceauth.NewSnapshotRevocation(ctx, serviceauth.SnapshotRevocationConfig{
		Load:       src.LiveDelegationRevocations,
		Refresh:    2 * time.Second,
		StaleAfter: 30 * time.Second,
		Timeout:    3 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("build billing revocation checker: %w", err)
	}
	// Process-lifetime singleton; the refresher's lifetime is the process's.
	checker.Start()
	log.Info().Msg("strict revocation checker active (snapshot over delegation_revocations)")
	return checker, nil
}
