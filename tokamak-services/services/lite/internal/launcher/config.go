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
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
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
	// AuthDatabaseURL and CoreDatabaseURL are the two services' database
	// logins. Compose gives each its own role owning only its own schema,
	// so core's process cannot read or change auth's tables; a single URL
	// for both is still accepted outside Compose.
	AuthDatabaseURL string
	CoreDatabaseURL string
	PublicURL       string // customer app and API, e.g. https://tokamak.example.com
	AdminPublicURL  string // platform console, e.g. https://admin.tokamak.example.com
	WebPort         int
	AdminPort       int
	DataDir         string
	BinDir          string
	WebRoot         string
	AdminRoot       string
	DocsRoot        string
	Environment     string // dev or prod, handed to every service
	AdminEmail      string
	AdminPassword   string
	AdminName       string
	StartTimeout    time.Duration
	// TrustedProxies are the peers (a TLS terminator in front of Lite) whose
	// X-Forwarded-* headers the front door passes on. Empty by default:
	// forwarding metadata from anyone else is replaced by what the
	// connection itself shows.
	TrustedProxies []netip.Prefix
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
		DataDir:       get("TOKAMAK_LITE_DATA_DIR", "/data"),
		BinDir:        get("TOKAMAK_LITE_BIN_DIR", "/app"),
		AdminEmail:    strings.ToLower(get("TOKAMAK_LITE_ADMIN_EMAIL", "")),
		AdminPassword: getenv("TOKAMAK_LITE_ADMIN_PASSWORD"),
		AdminName:     get("TOKAMAK_LITE_ADMIN_NAME", "Administrator"),
	}
	// Paths are made absolute before anything is derived from them: the
	// children run with BinDir as their working directory, so a relative
	// data directory would name a different place for core than for the
	// launcher.
	var err error
	if cfg.DataDir, err = absPath("TOKAMAK_LITE_DATA_DIR", cfg.DataDir); err != nil {
		return Config{}, err
	}
	if cfg.BinDir, err = absPath("TOKAMAK_LITE_BIN_DIR", cfg.BinDir); err != nil {
		return Config{}, err
	}
	for _, p := range []struct {
		name string
		dst  *string
		def  string
	}{
		{"TOKAMAK_LITE_WEB_ROOT", &cfg.WebRoot, filepath.Join(cfg.BinDir, "web")},
		{"TOKAMAK_LITE_ADMIN_ROOT", &cfg.AdminRoot, filepath.Join(cfg.BinDir, "admin")},
		{"TOKAMAK_LITE_DOCS_ROOT", &cfg.DocsRoot, filepath.Join(cfg.BinDir, "public-docs")},
	} {
		if *p.dst, err = absPath(p.name, get(p.name, p.def)); err != nil {
			return Config{}, err
		}
	}

	if cfg.AuthDatabaseURL, err = serviceDatabaseURL("AUTH", get, getenv); err != nil {
		return Config{}, err
	}
	if cfg.CoreDatabaseURL, err = serviceDatabaseURL("CORE", get, getenv); err != nil {
		return Config{}, err
	}
	if cfg.WebPort, err = port(get("TOKAMAK_LITE_WEB_PORT", "8080")); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_WEB_PORT: %w", err)
	}
	if cfg.AdminPort, err = port(get("TOKAMAK_LITE_ADMIN_PORT", "8081")); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_ADMIN_PORT: %w", err)
	}
	// Without an explicit public URL, the origin is the listener itself.
	if cfg.PublicURL, err = canonicalOrigin(get("TOKAMAK_LITE_PUBLIC_URL", fmt.Sprintf("http://localhost:%d", cfg.WebPort))); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_PUBLIC_URL: %w", err)
	}
	if cfg.AdminPublicURL, err = canonicalOrigin(get("TOKAMAK_LITE_ADMIN_PUBLIC_URL", fmt.Sprintf("http://localhost:%d", cfg.AdminPort))); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_ADMIN_PUBLIC_URL: %w", err)
	}
	if cfg.TrustedProxies, err = parsePrefixes(get("TOKAMAK_LITE_TRUSTED_PROXIES", "")); err != nil {
		return Config{}, fmt.Errorf("TOKAMAK_LITE_TRUSTED_PROXIES: %w", err)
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
	if err := cfg.normalizeDatabases(); err != nil {
		return Config{}, err
	}
	return cfg, cfg.validate()
}

// databaseURL builds the PostgreSQL URL from TOKAMAK_LITE_DB_* components,
// escaping each one, so a password may contain any character.
//
// svc is AUTH or CORE. The login is TOKAMAK_LITE_DB_<svc>_USER and
// TOKAMAK_LITE_DB_<svc>_PASSWORD, or, when the service-specific user is
// unset, the shared TOKAMAK_LITE_DB_USER and TOKAMAK_LITE_DB_PASSWORD.
func databaseURL(svc string, get func(key, def string) string, getenv func(string) string) (string, error) {
	host := get("TOKAMAK_LITE_DB_HOST", "")
	name := get("TOKAMAK_LITE_DB_NAME", "")
	userKey, passKey := "TOKAMAK_LITE_DB_"+svc+"_USER", "TOKAMAK_LITE_DB_"+svc+"_PASSWORD"
	if get(userKey, "") == "" {
		userKey, passKey = "TOKAMAK_LITE_DB_USER", "TOKAMAK_LITE_DB_PASSWORD" //nolint:gosec // G101: environment variable names, not credentials
	}
	user := get(userKey, "")
	if name == "" || user == "" {
		return "", fmt.Errorf("TOKAMAK_LITE_DB_HOST needs TOKAMAK_LITE_DB_NAME and TOKAMAK_LITE_DB_%s_USER (or TOKAMAK_LITE_DB_USER)", svc)
	}
	p, err := strconv.Atoi(get("TOKAMAK_LITE_DB_PORT", "5432"))
	if err != nil || p < 1 || p > 65535 {
		return "", errors.New("TOKAMAK_LITE_DB_PORT must be a TCP port")
	}
	mode := get("TOKAMAK_LITE_DB_SSLMODE", "disable")
	switch mode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return "", errors.New("TOKAMAK_LITE_DB_SSLMODE must be a PostgreSQL sslmode (disable, require, verify-full, ...)")
	}
	u := url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(host, strconv.Itoa(p)),
		Path:     "/" + name,
		RawQuery: url.Values{"sslmode": {mode}}.Encode(),
	}
	// The password is read untrimmed: leading or trailing spaces are legal.
	if pw := getenv(passKey); pw != "" {
		u.User = url.UserPassword(user, pw)
	} else {
		u.User = url.User(user)
	}
	return u.String(), nil
}

// serviceDatabaseURL resolves one service's database URL:
// TOKAMAK_LITE_<svc>_DATABASE_URL, else TOKAMAK_LITE_DATABASE_URL (shared),
// else the TOKAMAK_LITE_DB_* components.
func serviceDatabaseURL(svc string, get func(key, def string) string, getenv func(string) string) (string, error) {
	if v := get("TOKAMAK_LITE_"+svc+"_DATABASE_URL", ""); v != "" {
		return v, nil
	}
	if v := get("TOKAMAK_LITE_DATABASE_URL", ""); v != "" {
		return v, nil
	}
	if get("TOKAMAK_LITE_DB_HOST", "") == "" {
		return "", nil
	}
	return databaseURL(svc, get, getenv)
}

// canonicalOrigin reduces a public URL to the browser origin it names:
// lowercase scheme and host, no default port, no trailing slash. Anything a
// browser Origin header can never carry (userinfo, a path, a query or a
// fragment) is refused rather than silently dropped.
func canonicalOrigin(raw string) (string, error) {
	bad := errors.New("must be an http(s) origin with no path, query or credentials, like https://tokamak.example.com")
	if strings.ContainsAny(raw, "?#") {
		return "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return "", bad
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", bad
	}
	host, err := canonicalHost(u.Hostname())
	if err != nil {
		return "", err
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", bad
		}
		if (scheme != "http" || n != 80) && (scheme != "https" || n != 443) {
			host += ":" + strconv.Itoa(n)
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", bad
	}
	return scheme + "://" + host, nil
}

// canonicalHost spells a host the way a browser serializes it in an Origin
// header, or refuses it when that cannot be done reliably here: IP literals
// in their canonical form (IPv6 compressed, in brackets), DNS names in
// lowercase ASCII. Unicode names must be given in their punycode (xn--)
// form, and numeric shorthands a browser would rewrite (127.1, 0x7f.1) are
// refused.
func canonicalHost(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("must name a host")
	}
	if a, err := netip.ParseAddr(raw); err == nil {
		switch {
		case a.Zone() != "":
			return "", errors.New("an IPv6 zone is not allowed in a browser origin")
		case a.Is4In6():
			return "", errors.New("use the plain IPv4 address instead of an IPv4-mapped IPv6 address")
		case a.Is6():
			return "[" + a.String() + "]", nil
		}
		return a.String(), nil
	}
	if strings.Contains(raw, ":") {
		return "", fmt.Errorf("%q is not a valid IP address", raw)
	}
	for _, r := range raw {
		if r >= 0x80 {
			return "", fmt.Errorf("host %q must be ASCII: give an internationalized name in its punycode (xn--) form", raw)
		}
	}
	host := strings.ToLower(raw)
	for _, r := range host {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.' && r != '_' {
			return "", fmt.Errorf("host %q has a character a browser origin cannot carry", raw)
		}
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	last := labels[len(labels)-1]
	if last == "" || strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
		return "", fmt.Errorf("host %q looks like an IPv4 address but is not one in dotted-decimal form", raw)
	}
	return host, nil
}

// parsePrefixes reads a comma-separated list of CIDRs or single addresses.
func parsePrefixes(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			p, err := netip.ParsePrefix(part)
			if err != nil {
				return nil, fmt.Errorf("%q is not a CIDR", part)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address or CIDR", part)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// absPath resolves a configured path against the launcher's working
// directory.
func absPath(name, p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return abs, nil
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

// dbTarget is what a PostgreSQL URL connects to, without its credentials:
// lowercase host, explicit port (5432 by default), the database name (from
// the path, or a dbname option) and every other connection option.
type dbTarget struct {
	host, port, name string
	options          url.Values
}

// targetOptions are connection options that would choose another server or
// database than the URL's host, port and path. They are refused in the
// query (a URL that sets one would connect somewhere the checks never saw),
// except dbname given alone, without a path.
var targetOptions = []string{"host", "hostaddr", "port", "dbname", "service", "servicefile"}

// parseDBTarget reads a PostgreSQL URL into its target and its login,
// refusing any ambiguity about where it connects: a database given both in
// the path and as dbname, a repeated dbname, a multi-host authority, a
// target-changing option, or a login given both in the authority and as a
// user/password option.
func parseDBTarget(dsn string) (dbTarget, *url.Userinfo, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return dbTarget{}, nil, errors.New("not a valid URL")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return dbTarget{}, nil, errors.New("must be a postgres:// URL")
	}
	if u.Host == "" || strings.Contains(u.Host, ",") {
		return dbTarget{}, nil, errors.New("must name exactly one host")
	}
	q := u.Query()
	t := dbTarget{host: strings.ToLower(u.Hostname()), port: u.Port()}
	if t.port == "" {
		t.port = "5432"
	}
	t.name = strings.TrimPrefix(u.Path, "/")
	if strings.Contains(t.name, "/") {
		return dbTarget{}, nil, errors.New("has more than one path segment")
	}
	if names := q["dbname"]; len(names) > 0 {
		if len(names) > 1 || t.name != "" {
			return dbTarget{}, nil, errors.New("names its database more than once (path and dbname, or repeated dbname)")
		}
		t.name = names[0]
	}
	for _, k := range targetOptions {
		if k != "dbname" && q.Has(k) {
			return dbTarget{}, nil, fmt.Errorf("sets the connection option %q; give the server only as the URL's host and port", k)
		}
	}
	login := u.User
	if q.Has("user") || q.Has("password") {
		if login != nil || len(q["user"]) > 1 || len(q["password"]) > 1 {
			return dbTarget{}, nil, errors.New("gives its login more than once (in the URL and as user/password options)")
		}
		if q.Get("password") != "" {
			login = url.UserPassword(q.Get("user"), q.Get("password"))
		} else {
			login = url.User(q.Get("user"))
		}
	}
	for _, k := range []string{"user", "password", "dbname"} {
		q.Del(k)
	}
	t.options = q
	return t, login, nil
}

// dsn rebuilds a connection URL from a validated target and a login: the
// only form a child ever receives, so what it connects to is exactly what
// was checked.
func (t dbTarget) dsn(login *url.Userinfo) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     login,
		Host:     net.JoinHostPort(t.host, t.port),
		Path:     "/" + t.name,
		RawQuery: t.options.Encode(),
	}
	return u.String()
}

// normalizeDatabases validates both services' database URLs and replaces
// them with normalized ones rebuilt from the validated target. The two may
// differ only in their logins: freshness, the keyring claim and the user
// command all go through auth's connection, so core must be on that very
// database, or it would migrate and write another install's data with these
// keys. Errors name fields, never values (options can hold credentials).
func (c *Config) normalizeDatabases() error {
	targets := map[string]dbTarget{}
	logins := map[string]*url.Userinfo{}
	for svc, dsn := range map[string]string{"AUTH": c.AuthDatabaseURL, "CORE": c.CoreDatabaseURL} {
		if dsn == "" {
			return fmt.Errorf("no database for %s: set TOKAMAK_LITE_DB_HOST, TOKAMAK_LITE_DB_NAME and TOKAMAK_LITE_DB_%s_USER / TOKAMAK_LITE_DB_%s_PASSWORD (or a shared TOKAMAK_LITE_DB_USER / TOKAMAK_LITE_DB_PASSWORD), or TOKAMAK_LITE_%s_DATABASE_URL / TOKAMAK_LITE_DATABASE_URL", svc, svc, svc, svc)
		}
		t, login, err := parseDBTarget(dsn)
		if err != nil {
			return fmt.Errorf("the %s database URL %w", svc, err)
		}
		// PostgreSQL would otherwise default the database to the login
		// name, which differs between the two logins.
		if t.name == "" {
			return fmt.Errorf("the %s database URL names no database: set TOKAMAK_LITE_DB_NAME, or a database in the URL path", svc)
		}
		targets[svc], logins[svc] = t, login
	}
	if diff := targets["AUTH"].differences(targets["CORE"]); len(diff) > 0 {
		return fmt.Errorf("the auth and core database URLs must name the same database and differ only in user and password; they differ in: %s", strings.Join(diff, ", "))
	}
	c.AuthDatabaseURL = targets["AUTH"].dsn(logins["AUTH"])
	c.CoreDatabaseURL = targets["CORE"].dsn(logins["CORE"])
	return nil
}

// differences names the fields and option keys in which two targets differ:
// never their values, which can hold credentials (sslpassword, for one).
func (t dbTarget) differences(o dbTarget) []string {
	var diff []string
	if t.host != o.host {
		diff = append(diff, "host")
	}
	if t.port != o.port {
		diff = append(diff, "port")
	}
	if t.name != o.name {
		diff = append(diff, "database name")
	}
	keys := map[string]bool{}
	for k := range t.options {
		keys[k] = true
	}
	for k := range o.options {
		keys[k] = true
	}
	var opts []string
	for k := range keys {
		if strings.Join(t.options[k], "\x00") != strings.Join(o.options[k], "\x00") {
			opts = append(opts, k)
		}
	}
	sort.Strings(opts)
	for _, k := range opts {
		diff = append(diff, "option "+k)
	}
	return diff
}

func (c Config) validate() error {
	// Both origins are canonical here, so equal strings are the same origin.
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
	// The bootstrap administrator variables are judged by Bootstrap, which
	// knows whether the install is already initialized; leftovers must not
	// stop a restart or the user command.
	return nil
}

// HTTPS reports whether the customer origin is served over TLS.
func (c Config) HTTPS() bool { return strings.HasPrefix(c.PublicURL, "https://") }

// SecretsPath is where generated secrets persist across restarts.
func (c Config) SecretsPath() string { return filepath.Join(c.DataDir, "secrets", "lite.env") }

// Getenv is the process environment, for LoadConfig.
func Getenv(key string) string { return os.Getenv(key) }
