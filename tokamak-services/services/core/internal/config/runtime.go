package config

import "sync/atomic"

// This file implements the runtime configuration snapshot used by hot-reloadable
// admin settings (domain/adminconfig).
//
// The shared boot Config (Shared / GetGlobal) is mutated in place exactly once,
// before wiring, by adminconfig.ApplyOverrides. It is NOT safe to mutate after
// goroutines have started reading it. Online reload therefore never touches the
// boot instance: it clones the pristine baseline, applies the current overrides
// to the clone, and publishes the clone through an atomic pointer swap — the
// same pattern bootstrap/httpserver uses for its handler hot-swap. Call sites
// that want live values read Runtime() per use instead of holding a *Config.

var (
	pristinePtr atomic.Pointer[Config]
	runtimePtr  atomic.Pointer[Config]
)

// Clone returns a deep copy of c. Config is almost entirely value fields; the
// reference-typed members are copied explicitly so a published snapshot never
// aliases the boot instance. TestCloneCoversReferenceFields fails the build of
// this package's tests if a new reference-typed field is added without
// extending this method.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	if c.MCPAllowedOrigins != nil {
		out.MCPAllowedOrigins = append([]string(nil), c.MCPAllowedOrigins...)
	}
	if c.OAuthRedirectURIsExtra != nil {
		out.OAuthRedirectURIsExtra = append([]string(nil), c.OAuthRedirectURIsExtra...)
	}
	if c.LoginMethods != nil {
		out.LoginMethods = append([]string(nil), c.LoginMethods...)
	}
	if c.ClaudePoolAllowedHosts != nil {
		out.ClaudePoolAllowedHosts = append([]string(nil), c.ClaudePoolAllowedHosts...)
	}
	if c.InferenceDialectRefusals != nil {
		out.InferenceDialectRefusals = append([]string(nil), c.InferenceDialectRefusals...)
	}
	if c.GitHubBindings != nil {
		m := make(map[int64]int64, len(c.GitHubBindings))
		for k, v := range c.GitHubBindings {
			m[k] = v
		}
		out.GitHubBindings = m
	}
	if c.providerEntry != nil {
		pe := *c.providerEntry
		if pe.Endpoints != nil {
			pe.Endpoints = append([]EndpointConfig(nil), pe.Endpoints...)
		}
		if pe.Metadata != nil {
			m := make(map[string]string, len(pe.Metadata))
			for k, v := range pe.Metadata {
				m[k] = v
			}
			pe.Metadata = m
		}
		out.providerEntry = &pe
	}
	return &out
}

// CapturePristine stores a clone of cfg as the pristine baseline — the
// env-parsed state BEFORE any admin override is applied. Reload rebuilds start
// from this baseline; without it, clearing an override could never restore the
// environment value once the boot instance had been mutated.
func CapturePristine(cfg *Config) {
	if cfg != nil {
		pristinePtr.Store(cfg.Clone())
	}
}

// Pristine returns a fresh clone of the pristine baseline. Before
// CapturePristine has run (tests, partial boots) it falls back to cloning the
// boot config so callers always receive a private, mutable instance.
func Pristine() *Config {
	if p := pristinePtr.Load(); p != nil {
		return p.Clone()
	}
	return GetGlobal().Clone()
}

// PublishRuntime atomically replaces the runtime snapshot. The published
// Config must never be mutated afterwards — build a fresh clone per rebuild.
func PublishRuntime(cfg *Config) {
	if cfg != nil {
		runtimePtr.Store(cfg)
	}
}

// Runtime returns the current runtime configuration snapshot. Hot-reloadable
// settings must be read through this accessor per use, never captured at
// construction time. Before the first publish it falls back to the boot
// config, so behavior without the admin-settings subsystem is unchanged.
func Runtime() *Config {
	if c := runtimePtr.Load(); c != nil {
		return c
	}
	return GetGlobal()
}
