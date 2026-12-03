package launcher

import (
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
)

// Service names the three children. Billing is deliberately absent.
type Service string

const (
	Gateway Service = "gateway"
	Core    Service = "core"
	Auth    Service = "auth"
)

// prefix is the configuration contract's runtime prefix for a service.
func (s Service) prefix() string { return "TOKAMAK_" + strings.ToUpper(string(s)) + "_" }

// passthrough are process-level variables every child may need (TLS roots,
// outbound proxies to model providers, locale). Nothing service-specific.
var passthrough = []string{
	"PATH", "HOME", "TZ", "LANG", "LC_ALL", "TMPDIR",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"TOKAMAK_IMAGE_VERSION",
}

// Schemas Lite places the services in. Bootstrap (migrations, the service
// token, the first administrator) and the user command write to the auth
// schema, so the running auth service must read the same one.
const (
	authSchema = "tokamak_auth"
	coreSchema = "llm_api"
)

// owned are settings Lite must control: for the processes to find each
// other, for the launcher's health checks to mean anything, and for
// settings that must agree with bootstrap or with another service (schemas,
// secrets, the service token, the delegation key id and audience). Secrets
// are supplied through their TOKAMAK_LITE_* names instead. An operator value
// for one of these is ignored with a warning.
var owned = map[string]bool{}

func init() {
	for _, k := range []string{
		"TOKAMAK_GATEWAY_HTTP_PORT",
		"TOKAMAK_GATEWAY_CORE_URL",
		"TOKAMAK_GATEWAY_AUTH_URL",
		"TOKAMAK_GATEWAY_BILLING_URL",
		"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY",
		"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_KEY_ID",
		"TOKAMAK_GATEWAY_TRUSTED_PROXIES",
		"TOKAMAK_CORE_HTTP_PORT",
		"TOKAMAK_CORE_AUTH_URL",
		"TOKAMAK_CORE_DELEGATION_JWKS_URL",
		"TOKAMAK_CORE_DELEGATION_AUDIENCE",
		"TOKAMAK_CORE_BILLING_URL",
		"TOKAMAK_CORE_BILLING_MODE",
		"TOKAMAK_CORE_DB_DSN",
		"TOKAMAK_CORE_DB_SCHEMA",
		"TOKAMAK_CORE_AUTH_SERVICE_TOKEN",
		"TOKAMAK_CORE_MODEL_PROVIDER_SECRET",
		"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY",
		"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID",
		"TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET",
		"TOKAMAK_AUTH_HTTP_PORT",
		"TOKAMAK_AUTH_CORE_URL",
		"TOKAMAK_AUTH_DB_DSN",
		"TOKAMAK_AUTH_DB_SCHEMA",
		"TOKAMAK_AUTH_ENCRYPTION_SECRET",
		"TOKAMAK_AUTH_JWT_SIGNING_SECRET",
		"TOKAMAK_AUTH_PASSWORD_DIRECTORY",
		"TOKAMAK_AUTH_KEYCLOAK_ENABLED",
	} {
		owned[k] = true
	}
}

func local(port int) string { return fmt.Sprintf("http://127.0.0.1:%d", port) }

// Defaults returns Lite's configuration for one service, before operator
// overrides. Every key is a runtime name from the configuration catalog
// (contract/configenv/catalog.json); a test holds them to it.
func Defaults(svc Service, cfg Config, sec Secrets) map[string]string {
	origins := cfg.PublicURL + "," + cfg.AdminPublicURL
	secure := fmt.Sprint(cfg.HTTPS())
	switch svc {
	case Gateway:
		return map[string]string{
			"TOKAMAK_GATEWAY_HTTP_PORT":                    fmt.Sprint(GatewayPort),
			"TOKAMAK_GATEWAY_METRICS_PORT":                 fmt.Sprint(GatewayMetricsPort),
			"TOKAMAK_GATEWAY_CORE_URL":                     local(CorePort),
			"TOKAMAK_GATEWAY_AUTH_URL":                     local(AuthPort),
			"TOKAMAK_GATEWAY_BILLING_URL":                  "",
			"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY": sec.DelegationPrivateKey,
			"TOKAMAK_GATEWAY_AUTHZ_DELEGATION_KEY_ID":      "lite-1",
			"TOKAMAK_GATEWAY_REQUIRE_PERSISTENT_KEY":       "true",
			"TOKAMAK_GATEWAY_READYZ_PEERS":                 "core,auth",
			// The launcher's own front door is the only proxy in front.
			"TOKAMAK_GATEWAY_TRUSTED_PROXIES":      "127.0.0.1/32",
			"TOKAMAK_GATEWAY_CORS_ALLOWED_ORIGINS": origins,
			"TOKAMAK_GATEWAY_MCP_PUBLIC_URL":       cfg.PublicURL,
		}
	case Core:
		return map[string]string{
			"TOKAMAK_CORE_HTTP_PORT":                           fmt.Sprint(CorePort),
			"TOKAMAK_CORE_METRICS_PORT":                        fmt.Sprint(CoreMetricsPort),
			"TOKAMAK_CORE_DB_DSN":                              cfg.CoreDatabaseURL,
			"TOKAMAK_CORE_DB_SCHEMA":                           coreSchema,
			"TOKAMAK_CORE_AUTO_MIGRATE":                        "true",
			"TOKAMAK_CORE_AUTH_URL":                            local(AuthPort),
			"TOKAMAK_CORE_AUTH_SERVICE_TOKEN":                  sec.ServiceToken,
			"TOKAMAK_CORE_DELEGATION_JWKS_URL":                 local(GatewayPort) + "/.well-known/tokamak-authz-jwks.json",
			"TOKAMAK_CORE_DELEGATION_AUDIENCE":                 "tokamak-core",
			"TOKAMAK_CORE_MODEL_PROVIDER_SECRET":               sec.ModelProviderSecret,
			"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY":    sec.PoolEncryptionKey,
			"TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID": "lite-v1",
			"TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET":             sec.GuardrailsCloak,
			// No billing service: nothing is authorized or debited, usage is
			// still metered, and the apps hide wallets and deposits.
			"TOKAMAK_CORE_BILLING_URL":         "",
			"TOKAMAK_CORE_BILLING_MODE":        "DISABLED",
			"TOKAMAK_CORE_BILLING_UI_DISABLED": "true",
			// Personal organizations are provisioned at first sign-in, as in
			// the production profile.
			"TOKAMAK_CORE_ORG_PROVISIONING_ENABLED": "true",
			// Email and password, served by auth, is the only sign-in method.
			"TOKAMAK_CORE_LOGIN_METHODS":        "none",
			"TOKAMAK_CORE_PREVIEW_AUTH_MODE":    "oauth",
			"TOKAMAK_CORE_OAUTH_FRONTEND_URL":   cfg.PublicURL,
			"TOKAMAK_CORE_OAUTH_REDIRECT_URI":   cfg.PublicURL + "/auth/callback",
			"TOKAMAK_CORE_NOTIFICATION_APP_URL": cfg.PublicURL,
			"TOKAMAK_CORE_MCP_ALLOWED_ORIGINS":  cfg.PublicURL,
			// One host, local disk: no Redis, no S3.
			"TOKAMAK_CORE_MEDIA_STORAGE_BACKEND":      "local",
			"TOKAMAK_CORE_MEDIA_LOCAL_STORAGE_PATH":   filepath.Join(cfg.DataDir, "media"),
			"TOKAMAK_CORE_MEDIA_PUBLIC_URL":           cfg.PublicURL,
			"TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH": filepath.Join(cfg.DataDir, "capture"),
			"TOKAMAK_CORE_USAGE_JOURNAL_DIR":          filepath.Join(cfg.DataDir, "usage-journal"),
			"TOKAMAK_CORE_REMOTE_LLM_ENABLED":         "false",
			"TOKAMAK_CORE_MODEL_SYNC_ENABLED":         "false",
		}
	case Auth:
		// TOKAMAK_LITE_ADMIN_EMAIL is deliberately not passed on as
		// TOKAMAK_AUTH_SYSTEM_ADMIN_EMAIL: bootstrap-admin grants the first
		// administrator a durable platform Owner role by user id, and an
		// email allowlist would keep granting platform standing to that
		// address after the owner is retired.
		return map[string]string{
			"TOKAMAK_AUTH_HTTP_PORT":                fmt.Sprint(AuthPort),
			"TOKAMAK_AUTH_METRICS_PORT":             fmt.Sprint(AuthMetricsPort),
			"TOKAMAK_AUTH_DB_DSN":                   cfg.AuthDatabaseURL,
			"TOKAMAK_AUTH_DB_SCHEMA":                authSchema,
			"TOKAMAK_AUTH_CORE_URL":                 local(CorePort),
			"TOKAMAK_AUTH_JWT_SIGNING_SECRET":       sec.JWTSigningSecret,
			"TOKAMAK_AUTH_JWT_ISSUER":               "tokamak",
			"TOKAMAK_AUTH_ENCRYPTION_SECRET":        sec.AuthEncryptionSecret,
			"TOKAMAK_AUTH_REFRESH_COOKIE_SECURE":    secure,
			"TOKAMAK_AUTH_BROWSER_ORIGINS":          origins,
			"TOKAMAK_AUTH_PREVIEW_AUTH_MODE":        "oauth",
			"TOKAMAK_AUTH_KEYCLOAK_ENABLED":         "false",
			"TOKAMAK_AUTH_PASSWORD_DIRECTORY":       "local",
			"TOKAMAK_AUTH_PASSWORD_LOGIN_ENABLED":   "true",
			"TOKAMAK_AUTH_ORG_PROVISIONING_ENABLED": "true",
			"TOKAMAK_AUTH_MCP_PUBLIC_URL":           cfg.PublicURL,
			"TOKAMAK_AUTH_MCP_APP_URL":              cfg.PublicURL,
		}
	}
	return nil
}

// Environ builds one child's environment: the process basics, Lite's
// defaults for that service, then the operator's own TOKAMAK_<SERVICE>_*
// values. Another service's variables never leak in. It returns the
// environment and the operator keys it ignored because Lite owns them.
func Environ(svc Service, cfg Config, sec Secrets, parent []string) ([]string, []string) {
	vals := map[string]string{"TOKAMAK_ENVIRONMENT": cfg.Environment}
	parentMap := map[string]string{}
	for _, kv := range parent {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			parentMap[k] = v
		}
	}
	for _, k := range passthrough {
		if v, ok := parentMap[k]; ok {
			vals[k] = v
		}
	}
	for k, v := range Defaults(svc, cfg, sec) {
		vals[k] = v
	}
	var ignored []string
	for k, v := range parentMap {
		if !strings.HasPrefix(k, svc.prefix()) {
			continue
		}
		if owned[k] {
			if v != vals[k] {
				ignored = append(ignored, k)
			}
			continue
		}
		vals[k] = v
	}
	out := make([]string, 0, len(vals))
	for k, v := range vals {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	sort.Strings(ignored)
	return out, ignored
}

// localUserKeys are the auth settings the auth-local-user command shares
// with the running auth service. All are launcher-owned, so both always see
// the same values.
var localUserKeys = []string{"TOKAMAK_AUTH_DB_DSN", "TOKAMAK_AUTH_DB_SCHEMA", "TOKAMAK_AUTH_ENCRYPTION_SECRET"}

// LocalUserEnviron is the environment for the auth-local-user command: the
// auth database settings only, taken from the auth service's own defaults.
func LocalUserEnviron(cfg Config, sec Secrets, parent []string, extra map[string]string) []string {
	defaults := Defaults(Auth, cfg, sec)
	vals := map[string]string{}
	for _, k := range localUserKeys {
		vals[k] = defaults[k]
	}
	for _, kv := range parent {
		k, v, ok := strings.Cut(kv, "=")
		if ok && (k == "PATH" || k == "HOME" || k == "TZ" || k == "SSL_CERT_FILE" || k == "SSL_CERT_DIR") {
			vals[k] = v
		}
	}
	for k, v := range extra {
		vals[k] = v
	}
	out := make([]string, 0, len(vals))
	for k, v := range vals {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// describeDSN names the database for logs: host, port and database name
// only. Credentials may sit in the userinfo or in query parameters, so
// nothing else is printed.
func describeDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "(unparseable)"
	}
	p := u.Port()
	if p == "" {
		p = "5432"
	}
	return fmt.Sprintf("host %s port %s database %s", u.Hostname(), p, strings.TrimPrefix(u.Path, "/"))
}
