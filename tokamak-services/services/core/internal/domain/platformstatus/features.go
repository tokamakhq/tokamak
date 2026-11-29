package platformstatus

import (
	"fmt"
	"sort"
	"strings"
)

// Feature groups, in display order.
const (
	GroupPlatform      = "Platform"
	GroupIdentity      = "Identity and sign-in"
	GroupBilling       = "Billing"
	GroupInference     = "Inference"
	GroupData          = "Data and storage"
	GroupIntegrations  = "Integrations"
	GroupSecurity      = "Security"
	GroupObservability = "Observability"
)

// Groups lists the feature groups in display order.
var Groups = []string{
	GroupPlatform, GroupIdentity, GroupBilling, GroupInference,
	GroupData, GroupIntegrations, GroupSecurity, GroupObservability,
}

// Names of adminconfig's cross-service comparisons (domain/adminconfig/environment.go).
const (
	pairBillingService  = "Billing service token"
	pairBillingOps      = "Billing operations token"
	pairProviderSecret  = "Provider encryption rotation"
	pairClaudePoolKey   = "Claude Pool encryption rotation"
	pairGatewaySigning  = "Gateway signing rotation"
	poolEncryptionKey   = "TOKAMAK_CORE_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY"
	coreBillingMode     = "TOKAMAK_CORE_BILLING_MODE"
	billingDefaultPayer = "TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER"
)

// definitions is the feature catalog. Each rule reads only reported
// settings, probes and counts; a setting name is checked against the
// configuration catalog by the package tests, so a typo cannot silently read
// as "unset".
var definitions = []definition{
	// ── Platform ────────────────────────────────────────────────────────
	{id: "gateway", name: "API gateway", group: GroupPlatform, services: []string{"gateway"},
		description: "The public listener: authenticates callers, mints delegation tokens and proxies to core, auth and billing.",
		eval: func(c *evalCtx) Tri {
			c.reporting("gateway")
			c.probe(ProbeGatewayJWKS, "Delegation keys published")
			if present, known := c.set("gateway", "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY"); known && !present {
				level := LevelWarn
				if c.strict() {
					level = LevelFail
				}
				c.add(KindConfig, level, "Persistent signing key", "no AUTHZ_DELEGATION_PRIVATE_KEY: an ephemeral key only works with a single gateway replica")
			} else {
				c.require("gateway", "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_PRIVATE_KEY", "Persistent signing key", "")
			}
			if next, _ := c.set("gateway", "TOKAMAK_GATEWAY_AUTHZ_DELEGATION_NEXT_PRIVATE_KEY"); next {
				c.pair(pairGatewaySigning, "Signing key rotation", "the rotation key has the same fingerprint as the current one: the rotation changes nothing")
			}
			mode, known := c.lower("gateway", "TOKAMAK_GATEWAY_RATELIMIT_MODE")
			switch {
			case !known:
			case mode == "enforce" || mode == "on" || mode == "true" || mode == "1": // parseRateLimitMode's enforce spellings
				c.add(KindConfig, LevelOK, "Rate limiting", "enforce")
			case c.prod():
				c.add(KindConfig, LevelWarn, "Rate limiting", "mode is "+orDefault(mode)+"; production should enforce")
			default:
				c.add(KindConfig, LevelInfo, "Rate limiting", "mode is "+orDefault(mode))
			}
			return Yes
		}},
	{id: "core-api", name: "Core API", group: GroupPlatform, services: []string{"core"},
		description: "Inference routing, the catalog, usage and every /v1/admin surface.",
		eval: func(c *evalCtx) Tri {
			c.reporting("core")
			c.probe(ProbeCoreDatabase, "Database reachable")
			c.require("core", "TOKAMAK_CORE_DB_DSN", "Database connection", "core cannot start without it")
			c.require("core", "TOKAMAK_CORE_AUTH_SERVICE_TOKEN", "Core → auth service token", "core cannot call auth's internal API")
			return Yes
		}},
	{id: "auth-service", name: "Auth service", group: GroupPlatform, services: []string{"auth"},
		description: "Sessions, API keys, RBAC and the identity directory.",
		eval: func(c *evalCtx) Tri {
			c.reporting("auth")
			c.probe(ProbeAuthReady, "Auth ready")
			c.require("auth", "TOKAMAK_AUTH_DB_DSN", "Auth database", "auth runs without its store and most routes answer 404")
			c.require("auth", "TOKAMAK_AUTH_JWT_SIGNING_SECRET", "Session signing secret", "sessions cannot be issued")
			return Yes
		}},
	{id: "release-alignment", name: "Release alignment", group: GroupPlatform, services: []string{"gateway", "core", "auth", "billing"},
		description: "Every service runs the same image version, so a deploy finished everywhere.",
		eval: func(c *evalCtx) Tri {
			versions := map[string][]string{}
			for _, service := range Services {
				if view := c.view(service); view != nil {
					for _, version := range view.versions {
						versions[version] = append(versions[version], service)
					}
				}
			}
			switch len(versions) {
			case 0:
				c.add(KindLive, LevelUnknown, "Image versions", "no service reported an image version")
			case 1:
				for version, services := range versions {
					c.add(KindLive, LevelOK, "Image versions", version+" on "+strings.Join(services, ", "))
				}
			default:
				parts := []string{}
				for version, services := range versions {
					parts = append(parts, version+" ("+strings.Join(services, ", ")+")")
				}
				sort.Strings(parts)
				c.add(KindLive, LevelWarn, "Image versions", "services run different images: "+strings.Join(parts, "; "))
			}
			return Yes
		}},

	// ── Identity ────────────────────────────────────────────────────────
	{id: "oidc", name: "Single sign-on (OIDC / Keycloak)", group: GroupIdentity, services: []string{"core", "auth"},
		description: "Browser sign-in through the identity provider, and verification of its tokens.",
		eval: func(c *evalCtx) Tri {
			coreOn, coreKnown := c.flag("core", "TOKAMAK_CORE_KEYCLOAK_ENABLED")
			authOn, authKnown := c.flag("auth", "TOKAMAK_AUTH_KEYCLOAK_ENABLED")
			if !coreKnown && !authKnown {
				return Unknown
			}
			// Core decides whether the browser is sent to the provider
			// (/v1/auth-config, the token proxy); auth only validates what
			// comes back. Auth validating while core does not offer SSO is a
			// normal preview setup, not a fault.
			if !coreKnown {
				return Unknown
			}
			if !coreOn {
				detail := "KEYCLOAK_ENABLED is off in core: the sign-in page does not offer single sign-on"
				if authOn {
					detail += " (auth still validates provider tokens)"
				}
				c.add(KindConfig, LevelInfo, "Identity provider", detail)
				return No
			}
			c.require("core", "TOKAMAK_CORE_OIDC_BASE_URL", "Core identity provider URL", "the token proxy and /v1/auth-config have no provider")
			c.require("core", "TOKAMAK_CORE_OIDC_REALM", "Core realm", "the provider realm is unknown")
			switch {
			case !authKnown:
				c.add(KindConfig, LevelUnknown, "Auth validates provider tokens", "auth has not reported its configuration")
			case !authOn:
				c.add(KindConfig, LevelFail, "Auth validates provider tokens", "KEYCLOAK_ENABLED is off in auth: users reach the provider but their tokens are refused")
			default:
				c.require("auth", "TOKAMAK_AUTH_KEYCLOAK_ISSUER", "Auth issuer", "auth cannot validate provider tokens")
				c.require("auth", "TOKAMAK_AUTH_KEYCLOAK_JWKS_URL", "Auth JWKS URL", "auth cannot validate provider tokens")
			}
			c.probe(ProbeOIDCJWKS, "Provider signing keys reachable")
			return Yes
		}},
	{id: "preview-login", name: "Preview login (sandbox)", group: GroupIdentity, services: []string{"auth"},
		description: "Credential-free sign-in for local and preview stacks.",
		eval: func(c *evalCtx) Tri {
			mode, known := c.lower("auth", "TOKAMAK_AUTH_PREVIEW_AUTH_MODE")
			if !known {
				return Unknown
			}
			if mode != "local" {
				c.add(KindConfig, LevelInfo, "Preview mode", "PREVIEW_AUTH_MODE is "+orDefault(mode))
				return No
			}
			switch {
			case c.strict():
				c.add(KindConfig, LevelFail, "Allowed in this band", "anyone can sign in as the preview user; it must never run in "+c.in.Environment)
			default:
				c.add(KindConfig, LevelOK, "Allowed in this band", "dev only")
			}
			return Yes
		}},
	signInMethod("password-login", "Email and password", "password", "TOKAMAK_AUTH_PASSWORD_LOGIN_ENABLED",
		"Password sign-in against the identity directory, with reset by email."),
	signInMethod("email-code-login", "Emailed sign-in code", "email_code", "TOKAMAK_AUTH_EMAIL_CODE_LOGIN_ENABLED",
		"A one-time code sent by email instead of a password."),
	signInMethod("self-signup", "Self sign-up", "self_signup", "TOKAMAK_AUTH_SELF_SIGNUP_ENABLED",
		"People can create their own account."),
	{id: "invitation-email", name: "Invitation and account email", group: GroupIdentity, services: []string{"auth"},
		description: "SMTP for invitations, sign-in codes and password reset.",
		eval: func(c *evalCtx) Tri {
			on, known := c.set("auth", "TOKAMAK_AUTH_INVITATION_SMTP_HOST")
			if !known {
				return Unknown
			}
			if !on {
				c.add(KindConfig, LevelInfo, "SMTP host", "INVITATION_SMTP_HOST is unset: invitations are not emailed")
				return No
			}
			c.add(KindConfig, LevelOK, "SMTP host", "set")
			c.require("auth", "TOKAMAK_AUTH_INVITATION_SMTP_FROM", "Sender address", "mail has no From address")
			return Yes
		}},
	{id: "org-provisioning", name: "Organization provisioning", group: GroupIdentity, services: []string{"core", "auth"},
		description: "Creates personal organizations and wallets for new accounts.",
		eval: func(c *evalCtx) Tri {
			coreOn, coreKnown := c.flag("core", "TOKAMAK_CORE_ORG_PROVISIONING_ENABLED")
			authOn, authKnown := c.flag("auth", "TOKAMAK_AUTH_ORG_PROVISIONING_ENABLED")
			if !coreKnown || !authKnown {
				return Unknown
			}
			if coreOn != authOn {
				c.add(KindConfig, LevelFail, "Core and auth agree", fmt.Sprintf("ORG_PROVISIONING_ENABLED is %t in core but %t in auth: intents are never driven", coreOn, authOn))
				return Yes
			}
			if !coreOn {
				return No
			}
			c.add(KindConfig, LevelOK, "Core and auth agree", "on in both")
			return Yes
		}},
	{id: "idp-sync", name: "Directory sync", group: GroupIdentity, services: []string{"auth"},
		description: "Suspends accounts removed from the identity provider.",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("auth", "TOKAMAK_AUTH_IDP_SYNC_ENABLED")
			if !known {
				return Unknown
			}
			if !on {
				return No
			}
			c.require("auth", "TOKAMAK_AUTH_KEYCLOAK_SERVICE_CLIENT_ID", "Directory client", "sync cannot read the directory")
			c.require("auth", "TOKAMAK_AUTH_KEYCLOAK_SERVICE_CLIENT_SECRET", "Directory client secret", "sync cannot read the directory")
			return Yes
		}},

	// ── Billing ─────────────────────────────────────────────────────────
	{id: "billing-ledger", name: "Billing ledger", group: GroupBilling, services: []string{"core", "billing"},
		description: "Credit admission and settlement between core and the billing service.",
		eval: func(c *evalCtx) Tri {
			mode, known := c.billingMode()
			if !known {
				return Unknown
			}
			if mode == "" || mode == "DISABLED" {
				c.add(KindConfig, LevelInfo, "Billing mode", "DISABLED: requests are served without credit checks")
				return No
			}
			c.summary = "Mode " + mode
			c.require("core", "TOKAMAK_CORE_BILLING_URL", "Billing URL", "core cannot reach billing")
			c.require("core", "TOKAMAK_CORE_BILLING_SERVICE_TOKEN", "Core → billing token", "core cannot authenticate to billing")
			if c.reporting("billing") {
				c.require("billing", "TOKAMAK_BILLING_INTERNAL_TOKENS", "Billing accepts core", "billing does not register its internal API")
			}
			c.pair(pairBillingService, "Token matches billing", "core's token is not one billing accepts: every billing call is refused")
			c.probe(ProbeBillingReady, "Billing ready")
			if mode == "SHADOW" {
				c.add(KindConfig, LevelInfo, "Billing mode", "SHADOW: charges are computed but not enforced")
			}
			return Yes
		}},
	{id: "payments", name: "Card payments and deposits", group: GroupBilling, services: []string{"billing", "gateway"},
		description: "Credit purchases through the configured payment provider, and its webhooks.",
		eval: func(c *evalCtx) Tri {
			provider, known := c.lower("billing", billingDefaultPayer)
			if !known {
				if mode, _ := c.billingMode(); mode == "" || mode == "DISABLED" {
					c.add(KindConfig, LevelInfo, "Billing service", "not observed, and billing mode is DISABLED")
					return No
				}
				return Unknown
			}
			if provider == "" {
				c.add(KindConfig, LevelInfo, "Payment provider", "DEFAULT_PAYMENT_PROVIDER is unset: deposit routes are not registered")
				return No
			}
			c.summary = "Provider " + provider
			switch provider {
			case "stripe":
				c.require("billing", "TOKAMAK_BILLING_STRIPE_SECRET_KEY", "Stripe secret key", "billing cannot create payments")
				c.require("billing", "TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET", "Stripe webhook secret", "the webhook route is not mounted; paid deposits never credit")
				c.want("billing", "TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY", "Stripe publishable key", "embedded card entry answers 503")
			case "airwallex":
				c.require("billing", "TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID", "Airwallex client ID", "billing cannot create payments")
				c.require("billing", "TOKAMAK_BILLING_AIRWALLEX_API_KEY", "Airwallex API key", "billing cannot create payments")
				c.require("billing", "TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET", "Airwallex webhook secret", "the webhook route is not mounted; paid deposits never credit")
				c.require("billing", "TOKAMAK_BILLING_AIRWALLEX_ENV", "Airwallex environment", "demo or prod must be chosen")
			default:
				c.add(KindConfig, LevelFail, "Payment provider", "unknown provider "+provider)
			}
			band, _ := c.lower("billing", "TOKAMAK_BILLING_DEPLOYMENT_BAND") // stripegw.ParseBand folds case
			switch {
			case band == "":
				c.add(KindConfig, LevelFail, "Deployment band", "TOKAMAK_BILLING_DEPLOYMENT_BAND is unset")
			case c.prod() && band != "live":
				c.add(KindConfig, LevelFail, "Deployment band", "prod takes test-mode payments ("+band+")")
			default:
				c.add(KindConfig, LevelOK, "Deployment band", band)
			}
			c.require("gateway", "TOKAMAK_GATEWAY_BILLING_URL", "Gateway routes billing", "the gateway does not mount /v1/billing")
			c.require("billing", "TOKAMAK_BILLING_DELEGATION_JWKS_URL", "Billing verifies the gateway", "billing does not register /v1/billing")
			return Yes
		}},
	{id: "billing-ops", name: "Billing operations", group: GroupBilling, services: []string{"core", "billing"},
		description: "The console's wallet, deposit, refund and dispute tools.",
		eval: func(c *evalCtx) Tri {
			on, known := c.set("core", "TOKAMAK_CORE_BILLING_OPS_TOKEN")
			if !known {
				return Unknown
			}
			if !on {
				c.add(KindConfig, LevelInfo, "Operations token", "unset: /v1/admin/billing/ops answers 503")
				return No
			}
			if c.reporting("billing") {
				c.require("billing", "TOKAMAK_BILLING_OPS_TOKENS", "Billing accepts the token", "billing does not register its ops API")
				if provider, _ := c.lower("billing", billingDefaultPayer); provider == "" {
					c.add(KindConfig, LevelWarn, "Payments on", "billing mounts its ops API only when payments are on")
				}
			}
			c.pair(pairBillingOps, "Token matches billing", "core's operations token is not one billing accepts: console billing operations are refused")
			return Yes
		}},
	{id: "overage-breaker", name: "Overage breaker (AZ-29)", group: GroupBilling, services: []string{"core"},
		description: "Stops a route whose rated cost exceeded what was authorized.",
		eval: func(c *evalCtx) Tri {
			if mode, known := c.billingMode(); known && (mode == "" || mode == "DISABLED") {
				return No
			}
			switch open := c.in.OpenBreakers; {
			case open == nil:
				c.add(KindLive, LevelUnknown, "Tripped breakers", "could not be read")
			case *open > 0:
				c.add(KindLive, LevelWarn, "Tripped breakers", fmt.Sprintf("%d route/provider/pricing key(s) refused with 503 billing_unavailable until cleared", *open))
			default:
				c.add(KindLive, LevelOK, "Tripped breakers", "none")
			}
			return Yes
		}},

	// ── Inference ───────────────────────────────────────────────────────
	{id: "model-catalog", name: "Model catalog", group: GroupInference, services: []string{"core"},
		description: "Active providers and provider models that requests can be routed to.",
		eval: func(c *evalCtx) Tri {
			switch catalog := c.in.Catalog; {
			case catalog == nil:
				c.add(KindLive, LevelUnknown, "Routable models", "catalog could not be read")
			case catalog.ActiveProviders == 0:
				c.add(KindLive, LevelFail, "Active providers", fmt.Sprintf("0 of %d providers active: no request can be served", catalog.Providers))
			case catalog.ActiveProviderModels == 0:
				c.add(KindLive, LevelFail, "Routable models", "no active provider model")
			default:
				c.summary = fmt.Sprintf("%d active provider(s), %d active provider model(s)", catalog.ActiveProviders, catalog.ActiveProviderModels)
				c.add(KindLive, LevelOK, "Routable models", c.summary)
			}
			if present, known := c.set("core", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET"); known && !present {
				level := LevelWarn
				if c.strict() {
					level = LevelFail
				}
				c.add(KindConfig, level, "Provider key encryption", "MODEL_PROVIDER_SECRET is unset: the built-in development key encrypts provider keys")
			} else {
				c.require("core", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET", "Provider key encryption", "")
			}
			if previous, _ := c.set("core", "TOKAMAK_CORE_MODEL_PROVIDER_SECRET_PREVIOUS"); previous {
				c.pair(pairProviderSecret, "Encryption key rotation", "the rotation key has the same fingerprint as the current one: the rotation changes nothing")
			}
			return Yes
		}},
	toggle("model-sync", "Model sync", GroupInference, "core", "TOKAMAK_CORE_MODEL_SYNC_ENABLED",
		"Periodically refreshes provider model lists."),
	setting("catalog-sync-inbox", "Discovery inbox sync", GroupInference, "core", "TOKAMAK_CORE_CATALOG_SYNC_MODE",
		"Provider sync only records discovered models; administrators publish them (inbox mode). Off is legacy sync, which creates served models and offerings.",
		"inbox"),
	setting("price-source-offerings", "Prices from offerings", GroupInference, "core", "TOKAMAK_CORE_PRICE_SOURCE",
		"Inference routes by the offering order and charges the serving offering's sell price, with its cost version as the cost to serve (PRICE_SOURCE=offerings). Off is legacy (provider_models.pricing) or shadow (offering prices compared only).",
		"offerings"),
	{id: "remote-llm", name: "Bootstrap provider", group: GroupInference, services: []string{"core"},
		description: "A provider registered from the environment at boot (REMOTE_LLM_*).",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("core", "TOKAMAK_CORE_REMOTE_LLM_ENABLED")
			url, _ := c.set("core", "TOKAMAK_CORE_REMOTE_LLM_PROVIDER_URL")
			if !known {
				return Unknown
			}
			// Boot registers the provider only when both are set; the switch
			// alone (the example env ships it on) registers nothing.
			if !on || !url {
				if on {
					c.add(KindConfig, LevelInfo, "Provider URL", "REMOTE_LLM_PROVIDER_URL is empty: nothing is registered")
				}
				return No
			}
			c.add(KindConfig, LevelOK, "Provider URL", "set")
			return Yes
		}},
	{id: "claude-pool", name: "Claude Pool", group: GroupInference, services: []string{"core"},
		description: "Server-side pooled Claude credentials on the inference path.",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("core", "TOKAMAK_CORE_CLAUDE_POOL_ENABLED")
			if !known {
				return Unknown
			}
			if !on {
				return No
			}
			c.require("core", poolEncryptionKey, "Token encryption key", "pooled credentials cannot be decrypted")
			c.want("core", "TOKAMAK_CORE_REDIS_URL", "Shared session affinity (Redis)", "affinity is per replica, so prompt caches miss across pods")
			if previous, _ := c.set("core", poolEncryptionKey+"_PREVIOUS"); previous {
				c.pair(pairClaudePoolKey, "Encryption key rotation", "the rotation key has the same fingerprint as the current one: the rotation changes nothing")
			}
			return Yes
		}},
	{id: "byok", name: "Bring your own key", group: GroupInference, services: []string{"core"},
		description: "Organizations' own provider keys, metered and never charged.",
		eval: func(c *evalCtx) Tri {
			key, known := c.set("core", poolEncryptionKey)
			if !known {
				return Unknown
			}
			if !key {
				c.add(KindConfig, LevelInfo, "Encryption key", "BYOK needs "+poolEncryptionKey+"; key writes answer 503")
				return No
			}
			c.add(KindConfig, LevelOK, "Encryption key", "set")
			c.unsafe("core", "TOKAMAK_CORE_BYOK_ALLOW_ENDPOINT_OVERRIDE", "Official endpoints only")
			return Yes
		}},
	{id: "stream-early-commit", name: "Slow-stream early commit", group: GroupInference, services: []string{"core"},
		description: "Answers a slow streaming request with 200 and keep-alives before the provider responds.",
		eval: func(c *evalCtx) Tri {
			after, known := c.value("core", "TOKAMAK_CORE_STREAM_EARLY_COMMIT_AFTER")
			if !known {
				return Unknown
			}
			if isZeroDuration(after) {
				return No
			}
			c.summary = "After " + after
			if keepalive, _ := c.value("core", "TOKAMAK_CORE_STREAM_KEEPALIVE_INTERVAL"); isZeroDuration(keepalive) {
				c.add(KindConfig, LevelWarn, "Keep-alives", "STREAM_KEEPALIVE_INTERVAL is 0, so early commit has no effect")
			} else {
				c.add(KindConfig, LevelOK, "Keep-alives", "every "+keepalive)
			}
			return Yes
		}},
	{id: "dialect-refusals", name: "Refusals in the route's dialect", group: GroupInference, services: []string{"core"},
		description: "Credit, limit and traffic refusals written in each API's own error shape.",
		eval: func(c *evalCtx) Tri {
			routes, known := c.value("core", "TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS")
			if !known {
				return Unknown
			}
			if routes == "" {
				return No
			}
			c.summary = "Routes: " + routes
			return Yes
		}},
	{id: "traffic-limits", name: "Traffic limits", group: GroupInference, services: []string{"core"},
		description: "Concurrency and request-rate admission per scope.",
		eval: func(c *evalCtx) Tri {
			policy, known := c.value("core", "TOKAMAK_CORE_INFERENCE_TRAFFIC_POLICY")
			if !known {
				return Unknown
			}
			if policy == "" || policy == "{}" || policy == "null" {
				c.add(KindConfig, LevelInfo, "Policy", "empty: no admission limits")
				return No
			}
			c.add(KindConfig, LevelOK, "Policy", "set (edit it under Traffic limits)")
			return Yes
		}},

	// ── Data ────────────────────────────────────────────────────────────
	{id: "request-archive", name: "Request archive (S3)", group: GroupData, services: []string{"core"},
		description: "Archives request and response bodies to object storage.",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("core", "TOKAMAK_CORE_ARCHIVE_ENABLED")
			if !known {
				return Unknown
			}
			if !on {
				return No
			}
			c.require("core", "TOKAMAK_CORE_ARCHIVE_S3_BUCKET", "Bucket", "nothing is archived")
			c.want("core", "TOKAMAK_CORE_ARCHIVE_S3_ACCESS_KEY_ID", "Access key", "relies on ambient credentials")
			c.want("core", "TOKAMAK_CORE_ARCHIVE_S3_SECRET_ACCESS_KEY", "Secret key", "relies on ambient credentials")
			return Yes
		}},
	{id: "data-capture", name: "Data capture", group: GroupData, services: []string{"core"},
		description: "Per-organization capture of request records to a store; never billing evidence.",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("core", "TOKAMAK_CORE_CAPTURE_ENABLED")
			if !known {
				return Unknown
			}
			if !on {
				c.add(KindConfig, LevelInfo, "Kill switch", "CAPTURE_ENABLED is off")
				return No
			}
			c.want("core", "TOKAMAK_CORE_ARCHIVE_S3_BUCKET", "Platform store", "only organization-owned destinations work")
			c.unsafe("core", "TOKAMAK_CORE_CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS", "Public destinations only")
			return Yes
		}},
	{id: "media-storage", name: "Media storage", group: GroupData, services: []string{"core"},
		description: "Where uploaded and generated media is stored.",
		eval: func(c *evalCtx) Tri {
			backend, known := c.lower("core", "TOKAMAK_CORE_MEDIA_STORAGE_BACKEND")
			if !known {
				return Unknown
			}
			c.summary = "Backend " + orDefault(backend)
			switch backend {
			case "s3", "":
				c.require("core", "TOKAMAK_CORE_MEDIA_S3_BUCKET", "Media bucket", "uploads fail")
			case "local":
				level := LevelInfo
				if c.strict() {
					level = LevelWarn
				}
				c.add(KindConfig, level, "Backend", "local disk is not shared between replicas")
			default:
				c.add(KindConfig, LevelFail, "Backend", "unknown backend "+backend)
			}
			return Yes
		}},
	{id: "usage-retention", name: "Usage retention", group: GroupData, services: []string{"core"},
		description: "How long usage rows are kept before their partitions are dropped.",
		eval: func(c *evalCtx) Tri {
			days, known := c.value("core", "TOKAMAK_CORE_USAGE_RETENTION_DAYS")
			if !known {
				return Unknown
			}
			if days == "" || days == "0" {
				c.summary = "Kept forever"
			} else {
				c.summary = days + " days"
			}
			c.add(KindConfig, LevelInfo, "Retention", c.summary)
			return Yes
		}},
	{id: "guardrails", name: "Guardrails", group: GroupData, services: []string{"core"},
		description: "Per-organization masking, cloaking and blocking of sensitive content.",
		eval: func(c *evalCtx) Tri {
			if _, known := c.lookup("core", "TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET"); !known {
				return Unknown
			}
			c.want("core", "TOKAMAK_CORE_GUARDRAILS_CLOAK_SECRET", "Cloak secret", "cloak rules fall back to masking")
			return Yes
		}},

	// ── Integrations ────────────────────────────────────────────────────
	{id: "notification-email", name: "Budget alert email", group: GroupIntegrations, services: []string{"core"},
		description: "SMTP delivery of usage-limit and budget alerts.",
		eval: func(c *evalCtx) Tri {
			on, known := c.set("core", "TOKAMAK_CORE_NOTIFICATION_SMTP_HOST")
			if !known {
				return Unknown
			}
			if !on {
				c.add(KindConfig, LevelInfo, "SMTP host", "unset: alerts are recorded, email deliveries are skipped")
				return No
			}
			c.add(KindConfig, LevelOK, "SMTP host", "set")
			c.require("core", "TOKAMAK_CORE_NOTIFICATION_SMTP_FROM", "Sender address", "mail has no From address")
			return Yes
		}},
	{id: "insights-summaries", name: "Insights summaries", group: GroupIntegrations, services: []string{"core"},
		description: "A platform model that writes the insights day digests and prompt summaries.",
		eval: func(c *evalCtx) Tri {
			url, known := c.set("core", "TOKAMAK_CORE_INSIGHTS_SUMMARY_BASE_URL")
			model, _ := c.set("core", "TOKAMAK_CORE_INSIGHTS_SUMMARY_MODEL")
			if !known {
				return Unknown
			}
			if !url && !model {
				c.add(KindConfig, LevelInfo, "Platform model", "unset: only organizations with their own internal model get summaries")
				return No
			}
			c.require("core", "TOKAMAK_CORE_INSIGHTS_SUMMARY_BASE_URL", "Model endpoint", "summaries answer 503")
			c.require("core", "TOKAMAK_CORE_INSIGHTS_SUMMARY_MODEL", "Model", "summaries answer 503")
			c.want("core", "TOKAMAK_CORE_INSIGHTS_SUMMARY_API_KEY", "API key", "the endpoint is called without a key")
			return Yes
		}},
	{id: "github-evidence", name: "GitHub outcome evidence", group: GroupIntegrations, services: []string{"core"},
		description: "A GitHub App that links merged work to the requests behind it.",
		eval: func(c *evalCtx) Tri {
			on, known := c.set("core", "TOKAMAK_CORE_GITHUB_APP_ID")
			if !known {
				return Unknown
			}
			if !on {
				return No
			}
			c.require("core", "TOKAMAK_CORE_GITHUB_PRIVATE_KEY", "App private key", "core refuses to start")
			c.require("core", "TOKAMAK_CORE_GITHUB_WEBHOOK_SECRET", "Webhook secret", "core refuses to start")
			return Yes
		}},
	{id: "mcp", name: "MCP sign-in and service tokens", group: GroupIntegrations, services: []string{"auth", "gateway"},
		description: "OAuth for MCP clients and agent-held service tokens on /v1/mcp.",
		eval: func(c *evalCtx) Tri {
			public, known := c.value("auth", "TOKAMAK_AUTH_MCP_PUBLIC_URL")
			if !known {
				return Unknown
			}
			if public == "" {
				return No
			}
			c.require("auth", "TOKAMAK_AUTH_MCP_APP_URL", "Consent app URL", "MCP OAuth is not configured")
			if gateway, gatewayKnown := c.value("gateway", "TOKAMAK_GATEWAY_MCP_PUBLIC_URL"); gatewayKnown {
				if gateway == public {
					c.add(KindConfig, LevelOK, "Gateway agrees", gateway)
				} else {
					c.add(KindConfig, LevelWarn, "Gateway agrees", "gateway MCP URL is "+orDefault(gateway)+", auth's is "+public)
				}
			}
			return Yes
		}},

	// ── Security ────────────────────────────────────────────────────────
	{id: "service-trust", name: "Service-to-service trust", group: GroupSecurity, services: []string{"core", "billing"},
		description: "Core and billing verify the gateway's delegation tokens.",
		eval: func(c *evalCtx) Tri {
			if present, known := c.set("core", "TOKAMAK_CORE_DELEGATION_JWKS_URL"); !known {
				c.add(KindConfig, LevelUnknown, "Core verifies the gateway", "core has not reported")
			} else if present {
				c.add(KindConfig, LevelOK, "Core verifies the gateway", "delegation JWKS configured")
			} else {
				level := LevelWarn
				if c.strict() {
					level = LevelFail
				}
				c.add(KindConfig, level, "Core verifies the gateway", "TOKAMAK_DELEGATION_JWKS_URL is unset: core accepts calls without a delegation token")
			}
			c.unsafe("core", "TOKAMAK_CORE_DELEGATION_PERMISSIVE_REVOCATION", "Core revocation checks")
			if c.view("billing") != nil {
				c.unsafe("billing", "TOKAMAK_BILLING_DELEGATION_PERMISSIVE_REVOCATION", "Billing revocation checks")
			}
			return Yes
		}},
	{id: "admin-protection", name: "Admin authentication", group: GroupSecurity, services: []string{"core"},
		description: "Every development bypass of admin authentication is off.",
		eval: func(c *evalCtx) Tri {
			c.unsafe("core", "TOKAMAK_CORE_ADMIN_BYPASS", "ADMIN_BYPASS")
			c.unsafe("core", "TOKAMAK_CORE_DISABLE_ADMIN_AUTH", "DISABLE_ADMIN_AUTH")
			c.unsafe("core", "TOKAMAK_CORE_ENABLE_PREVIEW_BYPASS", "ENABLE_PREVIEW_BYPASS")
			return Yes
		}},
	{id: "impersonation", name: "Admin impersonation", group: GroupSecurity, services: []string{"core"},
		description: "Platform admins can act as an organization owner, with a signed audit trail.",
		eval: func(c *evalCtx) Tri {
			on, known := c.flag("core", "TOKAMAK_CORE_ADMIN_IMPERSONATION_ENABLED")
			if !known {
				return Unknown
			}
			if !on {
				return No
			}
			c.require("core", "TOKAMAK_CORE_IMPERSONATION_SIGNING_SECRET", "Signing secret", "core refuses to start")
			return Yes
		}},

	// ── Observability ───────────────────────────────────────────────────
	perService("tracing", "Tracing (OpenTelemetry)", "OTEL_ENABLED", "Distributed traces exported to the collector."),
	perService("profiling", "Continuous profiling (Pyroscope)", "PYROSCOPE_ENABLED", "CPU and memory profiles pushed to Pyroscope."),
}

// billingMode reads core's billing mode the way config.Load does: case
// does not matter, so "disabled" is DISABLED.
func (c *evalCtx) billingMode() (string, bool) {
	mode, known := c.value("core", coreBillingMode)
	return strings.ToUpper(mode), known
}

// signInMethod reads one switch from the auth service's live sign-in state
// (which includes console overrides), falling back to unknown without it.
func signInMethod(id, name, key, setting, description string) definition {
	return definition{id: id, name: name, group: GroupIdentity, services: []string{"auth"}, description: description,
		eval: func(c *evalCtx) Tri {
			c.lookup("auth", setting)
			if c.in.SignIn == nil {
				c.add(KindLive, LevelUnknown, "Auth sign-in settings", "could not be read from auth")
				return Unknown
			}
			on, capable := c.in.SignIn.Effective[key], c.in.SignIn.Capable[key]
			reason := c.in.SignIn.NotConfigured[key]
			switch {
			case on && capable:
				c.add(KindConfig, LevelOK, "Deployment can serve it", "dependencies configured")
			case on:
				c.add(KindConfig, LevelFail, "Deployment can serve it", orDefault(reason))
			case capable:
				c.add(KindConfig, LevelInfo, "Deployment can serve it", "ready; switch it on under Sign-in methods")
			case reason != "":
				c.add(KindConfig, LevelInfo, "Deployment can serve it", "not available: "+reason)
			}
			if on {
				return Yes
			}
			return No
		}}
}

// toggle is a feature that is exactly one boolean setting.
func toggle(id, name, group, service, setting, description string) definition {
	return definition{id: id, name: name, group: group, services: []string{service}, description: description,
		eval: func(c *evalCtx) Tri {
			on, known := c.flag(service, setting)
			if !known {
				return Unknown
			}
			if on {
				return Yes
			}
			return No
		}}
}

// setting is a feature switched by an enum setting, read the way its service
// parses it (trimmed, case-insensitive): Yes when the value is one of
// okValues, No for any other value, Unknown when the setting is unset or
// unreported.
func setting(id, name, group, service, envName, description string, okValues ...string) definition {
	return definition{id: id, name: name, group: group, services: []string{service}, description: description,
		eval: func(c *evalCtx) Tri {
			value, known := c.lower(service, envName)
			if !known || value == "" {
				return Unknown
			}
			for _, ok := range okValues {
				if value == strings.ToLower(ok) {
					return Yes
				}
			}
			return No
		}}
}

// perService is a feature switched by the same setting in every service.
func perService(id, name, key, description string) definition {
	return definition{id: id, name: name, group: GroupObservability, services: Services, description: description,
		eval: func(c *evalCtx) Tri {
			enabled, observed := []string{}, 0
			for _, service := range Services {
				on, known := c.flag(service, "TOKAMAK_"+strings.ToUpper(service)+"_"+key)
				if !known {
					continue
				}
				observed++
				if on {
					enabled = append(enabled, service)
				}
			}
			if observed == 0 {
				return Unknown
			}
			if len(enabled) == 0 {
				return No
			}
			level := LevelOK
			if len(enabled) < observed {
				level = LevelInfo
			}
			c.add(KindConfig, level, "Services", "on in "+strings.Join(enabled, ", "))
			return Yes
		}}
}

func orDefault(value string) string {
	if value == "" {
		return "unset"
	}
	return value
}

func isZeroDuration(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "0" || trimmed == "0s" || trimmed == "0ms"
}
