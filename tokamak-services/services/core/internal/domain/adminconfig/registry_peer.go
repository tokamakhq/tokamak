package adminconfig

import (
	"errors"
	"strconv"
)

// This file is rule 5's exception: the bounded set of settings owned by a
// PEER service that the platform console may nonetheless edit.
//
// Core cannot see another binary's environment, so a peer key can never be
// applied to core's own config.Config — it is stored as an override and
// delivered over GET /v1/internal/runtime-config/<service>, which the peer
// polls and republishes into its own runtime. That makes the delivery path,
// not the registry, the thing that decides whether a peer key can be hot: a
// key belongs here only once its consumer reads the delivered snapshot per
// use rather than a boot-time copy. A hot label on a boot-copied setting
// would lie to the operator, exactly as it would for core (rule 6).
//
// These entries are keyed by the catalog RUNTIME name (TOKAMAK_GATEWAY_…),
// which is what buildRegistry uses as the ConfigKey for a non-core entry and
// what the delivery endpoint returns. The core-key overlay maps cannot be
// reused: TestOverlayReferencesExistingKeys pins every name in them to a core
// catalog key.

type peerEntry struct {
	Category    string
	Description string
	Options     []string
	Validate    func(value string) error
	Reload      ReloadClass
}

// nonNegativeRate validates a requests-per-minute setting. Zero is
// deliberately legal: the gateway reads RPM 0 as "this dimension is off",
// which is a real thing an operator may want for one dimension while leaving
// the others enforcing. Negative values are rejected here rather than
// silently clamped so the operator sees the refusal — the generic int
// validator in validation.go accepts them.
func nonNegativeRate(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("setting requires a whole number")
	}
	if n < 0 {
		return errors.New("setting cannot be negative")
	}
	return nil
}

// positiveCeiling validates a concurrency ceiling, where — unlike an RPM —
// zero is NOT "unbounded". The gateway's normalize() rewrites a non-positive
// inflight ceiling to its built-in default (2000 global, 500 inference), so
// saving 0 here would not remove the limit; it would quietly restore the
// default while the console showed 0. Refusing is the only answer that leaves
// the operator with an accurate picture. To actually raise the ceiling, set a
// large number.
func positiveCeiling(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("setting requires a whole number")
	}
	if n < 1 {
		return errors.New("concurrency ceiling must admit at least one request; zero does not mean unlimited")
	}
	return nil
}

const (
	catRateLimiting     = "Rate limiting"
	catAdmissionControl = "Admission control"
)

// peerEditable promotes peer catalog keys from read-only metadata to editable.
// Every key here MUST exist in the catalog for its service; a peer-service
// pinning test in registry_build_test.go fails on a name that does not.
var peerEditable = map[string]peerEntry{
	"TOKAMAK_GATEWAY_RATELIMIT_MODE": {
		Category:    catRateLimiting,
		Description: "Gateway rate limiting: off, observe (count only), or enforce",
		Options:     []string{"off", "observe", "enforce"},
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RATELIMIT_FAIL_MODE": {
		Category:    catRateLimiting,
		Description: "Behaviour when the limiter itself cannot decide: open (allow) or closed (refuse)",
		Options:     []string{"open", "closed"},
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_ANON_IP_RPM": {
		Category:    catRateLimiting,
		Description: "Requests per minute per client IP for unauthenticated traffic (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_AUTHFAIL_IP_RPM": {
		Category:    catRateLimiting,
		Description: "Failed-credential attempts per minute per client IP (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_KEY_INFERENCE_RPM": {
		Category:    catRateLimiting,
		Description: "Inference requests per minute per API key (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_KEY_INFERENCE_BURST": {
		Category:    catRateLimiting,
		Description: "Burst allowance for the per-key inference limit (0 falls back to the RPM)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_KEY_MANAGEMENT_RPM": {
		Category:    catRateLimiting,
		Description: "Management-API requests per minute per API key (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_SESSION_RPM": {
		Category:    catRateLimiting,
		Description: "Requests per minute per browser session (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_ORG_RPM": {
		Category:    catRateLimiting,
		Description: "Requests per minute aggregated across one organization (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_BILLING_MUTATION_RPM": {
		Category:    catRateLimiting,
		Description: "Billing mutations per minute per principal (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_RL_INGEST_KEY_RPM": {
		Category:    catRateLimiting,
		Description: "Usage-ingest requests per minute per ingest key (0 disables)",
		Validate:    nonNegativeRate,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_MAX_INFLIGHT": {
		Category:    catAdmissionControl,
		Description: "Maximum concurrent in-flight requests across the gateway; excess is shed with 503 (minimum 1)",
		Validate:    positiveCeiling,
		Reload:      ReloadHot,
	},
	"TOKAMAK_GATEWAY_MAX_INFLIGHT_INFERENCE": {
		Category:    catAdmissionControl,
		Description: "Maximum concurrent in-flight inference requests, nested inside the global ceiling (minimum 1)",
		Validate:    positiveCeiling,
		Reload:      ReloadHot,
	},
}
