package configenv

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// permissive reports whether the value selects the permissive revocation stub.
// Resolve normalizes this key to exactly "1" or "0" before validation runs, but
// this reads the general shape anyway: a validator that only recognizes the
// normalized form silently stops protecting anything if that normalization is
// ever moved or removed.
func permissive(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func validateProduction(service string, env map[string]string) error {
	require := func(key string, min int) error {
		v := strings.TrimSpace(env[key])
		if len(v) < min || strings.Contains(strings.ToLower(v), "dev-local") || strings.Contains(v, "dev-only-model-provider-secret") || strings.Contains(v, "svc_tokamak_auth_service_token_dev") {
			return fmt.Errorf("PROD_%s: %s requires explicit production configuration", strings.ToUpper(service), key)
		}
		return nil
	}
	switch service {
	case "gateway":
		if err := require("AUTHZ_DELEGATION_KEY_ID", 1); err != nil {
			return err
		}
		key, err := base64.StdEncoding.DecodeString(env["AUTHZ_DELEGATION_PRIVATE_KEY"])
		if err != nil || len(key) != 64 {
			return fmt.Errorf("PROD_GATEWAY_DELEGATION_PRIVATE_KEY: a stable Ed25519 private key is required")
		}
	case "auth":
		for _, key := range []string{"JWT_SIGNING_SECRET", "TOKAMAK_AUTH_ENCRYPTION_SECRET"} {
			if err := require(key, 32); err != nil {
				return err
			}
		}
		if env["PREVIEW_AUTH_MODE"] == "local" {
			return fmt.Errorf("PROD_AUTH_PREVIEW_AUTH_MODE: local preview login is forbidden")
		}
	case "core":
		for _, key := range []string{"MODEL_PROVIDER_SECRET", "TOKAMAK_AUTH_SERVICE_TOKEN"} {
			if err := require(key, 32); err != nil {
				return err
			}
		}
		if err := require("TOKAMAK_DELEGATION_JWKS_URL", 1); err != nil {
			return err
		}
		// Core now builds a strict revocation checker over its own
		// delegation_revocations table (gateway/delegation.ProvideRevocationChecker),
		// which fails closed when the set cannot be read. What production must
		// still forbid is the escape hatch: the permissive stub is a dev/CI
		// opt-in, and a production label may not imply strict revocation while
		// the process is running the checker that cannot refuse anything.
		//
		// Same rule as billing below, deliberately spelled out rather than
		// shared: these two cases diverge on everything else, and folding them
		// together invites a later edit to relax one by touching the other.
		if permissive(env["TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION"]) {
			return fmt.Errorf("PROD_CORE_DELEGATION_PERMISSIVE_REVOCATION: permissive revocation is forbidden")
		}
	case "billing":
		if permissive(env["TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION"]) {
			return fmt.Errorf("PROD_BILLING_DELEGATION_PERMISSIVE_REVOCATION: permissive revocation is forbidden")
		}
		// The default payment provider is the payments switch: while it is unset
		// billing drops every provider credential at load (httpapi.LoadConfig), so
		// a key that arrives with a whole-item secret store turns nothing on and
		// needs no band.
		if strings.TrimSpace(env["TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER"]) != "" {
			if env["TOKAMAK_BILLING_DEPLOYMENT_BAND"] != "live" {
				return fmt.Errorf("PROD_BILLING_DEPLOYMENT_BAND: configured payments require live band")
			}
		}
	}
	return nil
}
