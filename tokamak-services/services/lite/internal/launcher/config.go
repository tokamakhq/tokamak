// Package launcher runs Tokamak Lite: the gateway, core and auth binaries as
// child processes of one container, the customer and admin web apps served
// as static files, and a first boot that needs nothing but a PostgreSQL URL.
//
// It changes no service behaviour. Each child gets only its own service's
// configuration (the configuration contract forbids some variables per
// service, and a shared environment would trip it), the services keep
// talking to each other over HTTP with the gateway's delegation tokens, and
// billing is simply not started.
package launcher

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Internal ports. They sit away from the public web port (8080 by default)
// that the gateway would otherwise also want.
const (
	GatewayPort        = 18080
	CorePort           = 18090
	AuthPort           = 18092
	GatewayMetricsPort = 19092
	CoreMetricsPort    = 19091
	AuthMetricsPort    = 19093
)

// Config is the launcher's own configuration, read from TOKAMAK_LITE_*.
type Config struct {
	DatabaseURL    string
	PublicURL      string // customer app and API, e.g. https://tokamak.example.com
	AdminPublicURL string // platform console, e.g. https://admin.tokamak.example.com
	WebPort        int
	AdminPort      int
	DataDir        string
	BinDir         string
	WebRoot        string
	AdminRoot      string
	DocsRoot       string
	Environment    string // dev or prod, handed to every service
	AdminEmail     string
	AdminPassword  string
	AdminName      string
	StartTimeout   time.Duration
}

// LoadConfig reads the environment. getenv is os.Getenv outside tests.
func LoadConfig(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	cfg := Config{
		DatabaseURL:    get("TOKAMAK_LITE_DATABASE_URL", ""),
		PublicURL:      strings.TrimRight(get("TOKAMAK_LITE_PUBLIC_URL", "http://localhost:8080"), "/"),
		AdminPublicURL: strings.TrimRight(get("TOKAMAK_LITE_ADMIN_PUBLIC_URL", "http://localhost:8081"), "/"),
		DataDir:        get("TOKAMAK_LITE_DATA_DIR", "/data"),
		BinDir:         get("TOKAMAK_LITE_BIN_DIR", "/app"),
		AdminEmail:     strings.ToLower(get("TOKAMAK_LITE_ADMIN_EMAIL", "")),
		AdminPassword:  getenv("TOKAMAK_LITE_ADMIN_PASSWORD"),
		AdminName:      get("TOKAMAK_LITE_ADMIN_NAME", "Administrator"),
	}
	cfg.WebRoot = get("TOKAMAK_LITE_WEB_ROOT", filepath.Join(cfg.BinDir, "web"))
	cfg.AdminRoot = get("TOKAMAK_LITE_ADMIN_ROOT", filepath.Join(cfg.BinDir, "admin"))
	cfg.DocsRoot = get("TOKAMAK_LITE_DOCS_ROOT", filepath.Join(cfg.BinDir, "public-docs"))

	var err error
	if cfg.WebPort, err = port(get("TOKAMAK_LITE_WEB_PORT", "8080")); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_WEB_PORT: %w", err)
	}
	if cfg.AdminPort, err = port(get("TOKAMAK_LITE_ADMIN_PORT", "8081")); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_ADMIN_PORT: %w", err)
	}
	if cfg.StartTimeout, err = time.ParseDuration(get("TOKAMAK_LITE_START_TIMEOUT", "180s")); err != nil || cfg.StartTimeout <= 0 {
		return Config{}, errors.New("TOKAMAK_LITE_START_TIMEOUT must be a positive duration")
	}

	// The configuration contract's production profile requires a secure
	// refresh cookie and https browser origins. An http address can only be
	// a local evaluation, so it runs under the dev profile unless the
	// operator says otherwise (and then the contract refuses it, loudly).
	cfg.Environment = strings.ToLower(get("TOKAMAK_ENVIRONMENT", ""))
	if cfg.Environment == "" {
		cfg.Environment = "prod"
		if !cfg.HTTPS() {
			cfg.Environment = "dev"
		}
	}
	return cfg, cfg.validate()
}

func port(raw string) (int, error) {
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return 0, errors.New("must be a TCP port")
	}
	switch p {
	case GatewayPort, CorePort, AuthPort, GatewayMetricsPort, CoreMetricsPort, AuthMetricsPort:
		return 0, fmt.Errorf("%d is reserved for an internal service", p)
	}
	return p, nil
}

func (c Config) validate() error {
	if c.DatabaseURL == "" {
		return errors.New("TOKAMAK_LITE_DATABASE_URL is required (postgres://user:password@host:5432/db?sslmode=disable)")
	}
	if u, err := url.Parse(c.DatabaseURL); err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return errors.New("TOKAMAK_LITE_DATABASE_URL must be a postgres:// URL")
	}
	for name, raw := range map[string]string{"TOKAMAK_LITE_PUBLIC_URL": c.PublicURL, "TOKAMAK_LITE_ADMIN_PUBLIC_URL": c.AdminPublicURL} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") {
			return fmt.Errorf("%s must be an http(s) origin with no path, like https://tokamak.example.com", name)
		}
	}
	if c.PublicURL == c.AdminPublicURL {
		return errors.New("TOKAMAK_LITE_ADMIN_PUBLIC_URL must differ from TOKAMAK_LITE_PUBLIC_URL: the console is a separate origin")
	}
	if c.WebPort == c.AdminPort {
		return errors.New("TOKAMAK_LITE_WEB_PORT and TOKAMAK_LITE_ADMIN_PORT must differ")
	}
	if c.Environment != "dev" && c.Environment != "prod" {
		return errors.New("TOKAMAK_ENVIRONMENT must be dev or prod for Tokamak Lite")
	}
	if c.Environment == "prod" && (!c.HTTPS() || !strings.HasPrefix(c.AdminPublicURL, "https://")) {
		return errors.New("TOKAMAK_ENVIRONMENT=prod needs https public URLs; put a TLS proxy in front and set TOKAMAK_LITE_PUBLIC_URL / TOKAMAK_LITE_ADMIN_PUBLIC_URL to its https addresses")
	}
	if (c.AdminEmail == "") != (c.AdminPassword == "") {
		return errors.New("set TOKAMAK_LITE_ADMIN_EMAIL and TOKAMAK_LITE_ADMIN_PASSWORD together")
	}
	return nil
}

// HTTPS reports whether the customer origin is served over TLS.
func (c Config) HTTPS() bool { return strings.HasPrefix(c.PublicURL, "https://") }

// SecretsPath is where generated secrets persist across restarts.
func (c Config) SecretsPath() string { return filepath.Join(c.DataDir, "secrets", "lite.env") }

// Getenv is the process environment, for LoadConfig.
func Getenv(key string) string { return os.Getenv(key) }
