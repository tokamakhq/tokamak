package adminconfig

import (
	"testing"

	"tokamak/contract/configenv"
)

// TestCoreCatalogClassificationIsPinned pins the platform-settings class of
// every exposable core catalog key. When a new key is added to the configenv
// catalog this test FAILS until the key is consciously triaged: extend the
// rules or name lists in registry_overlay.go, then add the key here with the
// class the rules now produce. Never make this test pass by deleting entries
// you have not reasoned about — the classes are the security review.
func TestCoreCatalogClassificationIsPinned(t *testing.T) {
	golden := map[string]string{
		"TOKAMAK_MCP_ALLOWED_ORIGINS":                               "hidden",
		"ADMIN_BYPASS":                                              "hidden",
		"API_KEY_DEFAULT_TTL":                                       "editable-restart",
		"API_KEY_MAX_PER_USER":                                      "editable-restart",
		"API_KEY_MAX_TTL":                                           "editable-restart",
		"API_KEY_PREFIX":                                            "editable-restart",
		"ARCHIVE_BUFFER_SIZE":                                       "editable-restart",
		"ARCHIVE_COMPRESSION":                                       "editable-restart",
		"ARCHIVE_ENABLED":                                           "editable-restart",
		"ARCHIVE_PRESIGN_TTL":                                       "editable-restart",
		"ARCHIVE_S3_BUCKET":                                         "readonly",
		"ARCHIVE_S3_ENDPOINT":                                       "readonly",
		"ARCHIVE_S3_KEY_PREFIX":                                     "readonly",
		"ARCHIVE_S3_REGION":                                         "readonly",
		"ARCHIVE_S3_USE_PATH_STYLE":                                 "readonly",
		"ARCHIVE_WORKERS":                                           "editable-restart",
		"BILLING_UI_DISABLED":                                       "readonly",
		"CAPTURE_ENABLED":                                           "editable-restart",
		"CAPTURE_FLUSH_INTERVAL":                                    "editable-restart",
		"CAPTURE_LOCAL_STORAGE_PATH":                                "readonly",
		"CAPTURE_MAX_ATTEMPTS":                                      "editable-restart",
		"CAPTURE_MAX_RESPONSE_BYTES":                                "editable-restart",
		"CAPTURE_MEMORY_BUDGET_BYTES":                               "editable-restart",
		"CAPTURE_OUTBOX_MAX_BYTES":                                  "editable-restart",
		"CAPTURE_PLATFORM_QUOTA_BYTES":                              "editable-restart",
		"CAPTURE_POLICY_TTL":                                        "editable-restart",
		"CAPTURE_PRESIGN_TTL":                                       "editable-restart",
		"CAPTURE_QUEUE_SIZE":                                        "editable-restart",
		"CAPTURE_RETENTION_INTERVAL":                                "editable-restart",
		"CAPTURE_S3_KEY_PREFIX":                                     "editable-restart",
		"CAPTURE_UPLOAD_INTERVAL":                                   "editable-restart",
		"CAPTURE_UPLOAD_WORKERS":                                    "editable-restart",
		"CAPTURE_BATCH_ROWS":                                        "editable-restart",
		"CAPTURE_DB_MAX_OPEN":                                       "editable-restart",
		"CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS":               "readonly",
		"AUTH_CLOCK_SKEW":                                           "hidden",
		"AUTO_MIGRATE":                                              "readonly",
		"CORS_EXTRA_ORIGINS":                                        "hidden",
		"DISABLE_ADMIN_AUTH":                                        "hidden",
		"ENABLE_PREVIEW_BYPASS":                                     "hidden",
		"ENVIRONMENT":                                               "readonly",
		"GIT_SHA":                                                   "readonly",
		"HTTP_PORT":                                                 "readonly",
		"INFERENCE_COOLDOWN_MAX":                                    "editable-hot",
		"INFERENCE_DIALECT_REFUSALS":                                "readonly",
		"INFERENCE_TRAFFIC_POLICY":                                  "editable-hot",
		"INTERNAL_EMAIL":                                            "hidden",
		"JWT_ACCESS_TOKEN_TTL":                                      "hidden",
		"JWT_ISSUER":                                                "hidden",
		"JWT_REFRESH_TOKEN_TTL":                                     "hidden",
		"KEYCLOAK_ENABLED":                                          "hidden",
		"KEYCLOAK_ISSUER":                                           "hidden",
		"KEYCLOAK_JWKS_URL":                                         "hidden",
		"LLM_API_LOG_FORMAT":                                        "readonly",
		"LLM_API_LOG_LEVEL":                                         "readonly",
		"LOG_FORMAT":                                                "editable-restart",
		"LOG_LEVEL":                                                 "editable-restart",
		"MEDIA_LOCAL_STORAGE_BASE_URL":                              "readonly",
		"MEDIA_LOCAL_STORAGE_PATH":                                  "readonly",
		"MEDIA_MAX_BYTES":                                           "editable-restart",
		"MEDIA_PROXY_DOWNLOAD":                                      "editable-restart",
		"MEDIA_PUBLIC_URL":                                          "editable-restart",
		"MEDIA_REMOTE_FETCH_TIMEOUT":                                "editable-restart",
		"MEDIA_RETENTION_DAYS":                                      "editable-restart",
		"MEDIA_S3_BUCKET":                                           "readonly",
		"MEDIA_S3_ENDPOINT":                                         "readonly",
		"MEDIA_S3_PUBLIC_ENDPOINT":                                  "readonly",
		"MEDIA_S3_REGION":                                           "readonly",
		"MEDIA_S3_URL_ENABLED":                                      "editable-restart",
		"MEDIA_S3_USE_PATH_STYLE":                                   "readonly",
		"MEDIA_STORAGE_BACKEND":                                     "readonly",
		"METRICS_PORT":                                              "readonly",
		"CATALOG_SYNC_MODE":                                         "readonly",
		"PRICE_SOURCE":                                              "readonly",
		"MODEL_SYNC_ENABLED":                                        "editable-hot",
		"MODEL_SYNC_INTERVAL_MINUTES":                               "editable-restart",
		"OAUTH_FRONTEND_URL":                                        "editable-hot",
		"LOGIN_METHODS":                                             "editable-hot",
		"TOKAMAK_OIDC_PUBLIC_URL":                                   "hidden",
		"OAUTH_REDIRECT_URI":                                        "hidden",
		"OAUTH_REDIRECT_URIS_EXTRA":                                 "hidden",
		"ORG_DOMAIN_DNS_SERVER":                                     "editable-restart",
		"ORG_DOMAIN_RECHECK_BATCH_SIZE":                             "editable-restart",
		"ORG_DOMAIN_RECHECK_GRACE":                                  "editable-restart",
		"ORG_DOMAIN_RECHECK_INTERVAL":                               "editable-restart",
		"ORG_PROVISIONING_BATCH_SIZE":                               "editable-restart",
		"ORG_PROVISIONING_ENABLED":                                  "editable-restart",
		"ORG_PROVISIONING_INTERVAL":                                 "editable-restart",
		"OTEL_ENABLED":                                              "readonly",
		"OTEL_ENVIRONMENT":                                          "readonly",
		"OTEL_EXPORTER_OTLP_ENDPOINT":                               "readonly",
		"OTEL_EXPORTER_OTLP_TIMEOUT":                                "readonly",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":                        "readonly",
		"OTEL_SERVICE_NAME":                                         "readonly",
		"OTEL_TRACES_SAMPLER_ARG":                                   "readonly",
		"PPROF_ADDR":                                                "readonly",
		"PPROF_ENABLED":                                             "readonly",
		"PREVIEW_AUTH_MODE":                                         "hidden",
		"PYROSCOPE_BASIC_AUTH_USER":                                 "readonly",
		"PYROSCOPE_BLOCK_PROFILE_RATE":                              "readonly",
		"PYROSCOPE_DEBUG":                                           "readonly",
		"PYROSCOPE_DISABLE_GC_RUNS":                                 "readonly",
		"PYROSCOPE_ENABLED":                                         "readonly",
		"PYROSCOPE_ENVIRONMENT":                                     "readonly",
		"PYROSCOPE_MUTEX_PROFILE_FRACTION":                          "readonly",
		"PYROSCOPE_PROFILE_TYPES":                                   "readonly",
		"PYROSCOPE_SERVER_ADDRESS":                                  "readonly",
		"PYROSCOPE_TENANT_ID":                                       "readonly",
		"REDIS_DB":                                                  "readonly",
		"REDIS_MIN_IDLE_CONNS":                                      "readonly",
		"REDIS_MODE":                                                "readonly",
		"REDIS_POOL_SIZE":                                           "readonly",
		"REDIS_SENTINEL_MASTER_NAME":                                "readonly",
		"REDIS_URL":                                                 "readonly",
		"RESPONSE_ROUTE_RETENTION_DAYS":                             "editable-restart",
		"SERVICE_NAME":                                              "readonly",
		"STREAM_EARLY_COMMIT_AFTER":                                 "editable-hot",
		"STREAM_IDLE_TIMEOUT":                                       "editable-hot",
		"STREAM_KEEPALIVE_INTERVAL":                                 "editable-hot",
		"STREAM_TIMEOUT":                                            "editable-restart",
		"SWAGGER_ASSETS_DIR":                                        "readonly",
		"TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION":                  "hidden",
		"TOKAMAK_AUTH_URL":                                          "readonly",
		"TOKAMAK_BILLING_ACTIVATION_LEASE_TTL":                      "hidden",
		"TOKAMAK_BILLING_CEILING_INPUT_SAFETY_BPS":                  "hidden",
		"TOKAMAK_BILLING_CHARGE_BACKOFF_BASE":                       "hidden",
		"TOKAMAK_BILLING_CHARGE_BACKOFF_MAX":                        "hidden",
		"TOKAMAK_BILLING_CHARGE_CLAIM_LEASE":                        "hidden",
		"TOKAMAK_BILLING_CHARGE_DISPATCH_BATCH":                     "hidden",
		"TOKAMAK_BILLING_CHARGE_DISPATCH_INTERVAL":                  "hidden",
		"TOKAMAK_BILLING_CHARGE_MAX_ATTEMPTS":                       "hidden",
		"TOKAMAK_BILLING_CLOCK_SKEW":                                "hidden",
		"TOKAMAK_BILLING_EVIDENCE_WINDOW":                           "hidden",
		"TOKAMAK_BILLING_FINALIZER_BATCH":                           "hidden",
		"TOKAMAK_BILLING_FINALIZER_INTERVAL":                        "hidden",
		"TOKAMAK_BILLING_FINALIZER_LEASE":                           "hidden",
		"TOKAMAK_BILLING_HTTP_TIMEOUT":                              "hidden",
		"TOKAMAK_BILLING_JOBS_ENABLED":                              "hidden",
		"TOKAMAK_BILLING_MAX_CHOICES_PER_REQUEST":                   "hidden",
		"TOKAMAK_BILLING_MAX_EXPOSURE_PER_SUBJECT":                  "hidden",
		"TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST":                    "hidden",
		"TOKAMAK_BILLING_MAX_IN_FLIGHT_PER_SUBJECT":                 "hidden",
		"TOKAMAK_BILLING_MAX_REQUEST_DURATION":                      "hidden",
		"TOKAMAK_BILLING_MAX_WEB_SEARCHES_PER_REQUEST":              "hidden",
		"TOKAMAK_BILLING_MODE":                                      "hidden",
		"TOKAMAK_BILLING_OUTBOX_DISPATCH_INTERVAL":                  "hidden",
		"TOKAMAK_BILLING_REAPER_INTERVAL":                           "hidden",
		"TOKAMAK_BILLING_RECONCILE_BATCH":                           "hidden",
		"TOKAMAK_BILLING_RECONCILE_ENABLED":                         "hidden",
		"TOKAMAK_BILLING_RECONCILE_INTERVAL":                        "hidden",
		"TOKAMAK_BILLING_SERVICE_TOKEN_SCOPE":                       "hidden",
		"TOKAMAK_BILLING_SETTLE_PERSIST_TIMEOUT":                    "hidden",
		"TOKAMAK_BILLING_URL":                                       "readonly",
		"TOKAMAK_CLAUDE_POOL_AFFINITY_TTL":                          "editable-restart",
		"TOKAMAK_CLAUDE_POOL_ALLOWED_HOSTS":                         "readonly",
		"TOKAMAK_BYOK_ALLOW_ENDPOINT_OVERRIDE":                      "readonly",
		"TOKAMAK_BYOK_ENDPOINT_OVERRIDES":                           "readonly",
		"TOKAMAK_CLAUDE_POOL_ENABLED":                               "editable-restart",
		"TOKAMAK_CLAUDE_POOL_MAX_RETRIES":                           "editable-restart",
		"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID":               "hidden",
		"TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY_ID_PREVIOUS":      "hidden",
		"TOKAMAK_CLAUDE_POOL_UTILIZATION_CEILING":                   "editable-restart",
		"TOKAMAK_CLAUDE_POOL_VALIDATION_BASE_URL":                   "readonly",
		"TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS": "hidden",
		"TOKAMAK_CORE_REALTIME_ENABLED":                             "editable-hot",
		"TOKAMAK_CORE_REALTIME_IDLE_TIMEOUT_SECONDS":                "editable-hot",
		"TOKAMAK_CORE_REALTIME_MAX_SESSIONS_PER_ORG":                "editable-hot",
		"TOKAMAK_CORE_REALTIME_MAX_SESSION_SECONDS":                 "editable-hot",
		"TOKAMAK_CORE_REALTIME_OUTPUT_CAP":                          "editable-hot",
		"TOKAMAK_CORE_REALTIME_TRANSCRIPTION_MODEL":                 "editable-hot",
		"TOKAMAK_CORE_SPEECH_ENABLED":                               "editable-hot",
		"TOKAMAK_CORE_SPEECH_FALLBACK_MODEL":                        "editable-hot",
		"TOKAMAK_CORE_SPEECH_FORMAT":                                "editable-hot",
		"TOKAMAK_CORE_SPEECH_MAX_INPUT_CHARS":                       "editable-hot",
		"TOKAMAK_CORE_SPEECH_MODEL":                                 "editable-hot",
		"TOKAMAK_CORE_SPEECH_RETRIES":                               "editable-hot",
		"TOKAMAK_CORE_SPEECH_VOICE":                                 "editable-hot",
		"TOKAMAK_CORE_DB_SCHEMA":                                    "readonly",
		"TOKAMAK_CORE_URL":                                          "readonly",
		"TOKAMAK_DELEGATION_AUDIENCE":                               "hidden",
		"TOKAMAK_DELEGATION_JWKS_URL":                               "hidden",
		"TOKAMAK_GITHUB_APPROVED_BINDINGS":                          "hidden",
		"TOKAMAK_GITHUB_APP_ID":                                     "hidden",
		"TOKAMAK_OIDC_BASE_URL":                                     "hidden",
		"TOKAMAK_OIDC_CLIENT_ID":                                    "hidden",
		"TOKAMAK_OIDC_REALM":                                        "hidden",
		"TOKAMAK_INSIGHTS_SUMMARY_BASE_URL":                         "readonly",
		"TOKAMAK_INSIGHTS_SUMMARY_CAPTURE_RETENTION":                "editable-restart",
		"TOKAMAK_INSIGHTS_SUMMARY_INTERVAL":                         "editable-restart",
		"TOKAMAK_INSIGHTS_SUMMARY_MODEL":                            "editable-restart",
		"TOKAMAK_INSIGHTS_SUMMARY_TIMEOUT":                          "editable-restart",
		"TOKAMAK_NOTIFICATION_APP_URL":                              "readonly",
		"TOKAMAK_NOTIFICATION_DISPATCH_INTERVAL":                    "editable-restart",
		"TOKAMAK_NOTIFICATION_SMTP_FROM":                            "readonly",
		"TOKAMAK_NOTIFICATION_SMTP_HOST":                            "readonly",
		"TOKAMAK_NOTIFICATION_SMTP_PORT":                            "readonly",
		"TOKAMAK_NOTIFICATION_SMTP_REQUIRE_TLS":                     "readonly",
		"TOKAMAK_NOTIFICATION_SMTP_USERNAME":                        "readonly",
		"TOKAMAK_INSIGHTS_LINK_INTERVAL":                            "editable-restart",
		"TOKAMAK_INSIGHTS_LINK_LOOKBACK":                            "editable-restart",
		"TOKAMAK_INSIGHTS_API_SESSION_GAP":                          "editable-restart",
		"TOKAMAK_ROUTING_EXPECTED_OUTPUT_TOKENS":                    "hidden",
		"TOKAMAK_RUN_MODE":                                          "readonly",
		"UNKNOWN_MODEL_REJECT_TTL":                                  "editable-restart",
		"USAGE_IDENTITY_MAINTENANCE":                                "readonly",
		"USAGE_JOURNAL_DIR":                                         "readonly",
		"USAGE_JOURNAL_MODE":                                        "readonly",
		"USAGE_RETENTION_DAYS":                                      "editable-restart",
		"USAGE_WRITER_BATCH":                                        "editable-restart",
		"USAGE_WRITER_BUFFER":                                       "editable-restart",
		"USAGE_WRITER_FLUSH_MS":                                     "editable-restart",
		"VERSION_TAG":                                               "readonly",
		"WORKSPACE_ORGANIZATION":                                    "hidden",
	}

	cat := configenv.ReadCatalog()
	forbidden := map[string]bool{}
	for _, k := range cat.Forbidden["core"] {
		forbidden[k] = true
	}
	retired := map[string]bool{}
	for _, k := range RetiredKeys {
		retired[k] = true
	}

	seen := map[string]bool{}
	for _, e := range cat.Entries {
		if e.Service != "core" || e.Sensitive || forbidden[e.Key] || retired[e.Key] {
			continue
		}
		seen[e.Key] = true
		got := string(classifyCore(e.Key))
		if got == "editable" {
			if hotKeys[e.Key] {
				got = "editable-hot"
			} else {
				got = "editable-restart"
			}
		}
		want, pinned := golden[e.Key]
		if !pinned {
			t.Errorf("catalog key %s is not triaged: classify it in registry_overlay.go and pin it here (rules currently produce %q)", e.Key, got)
			continue
		}
		if got != want {
			t.Errorf("classification drift for %s: pinned %q, rules produce %q", e.Key, want, got)
		}
	}
	for k := range golden {
		if !seen[k] {
			t.Errorf("golden key %s no longer exposable in the catalog (removed, sensitive, forbidden or retired) — drop it here after review", k)
		}
	}
}

// TestPeerEditableIsPinned pins the peer allowlist from both directions: every
// promoted key must still exist in its service's catalog (a rename or removal
// otherwise leaves a dead entry the delivery endpoint would never fill), and
// the promoted set itself is enumerated here so widening it is a reviewed
// change rather than a one-line edit in registry_peer.go.
//
// Unlike the core golden table this does NOT pin every peer catalog key: peer
// keys default to read-only, so a new one is inert until someone promotes it.
func TestPeerEditableIsPinned(t *testing.T) {
	golden := map[string]string{
		"TOKAMAK_GATEWAY_RATELIMIT_MODE":          "gateway",
		"TOKAMAK_GATEWAY_RATELIMIT_FAIL_MODE":     "gateway",
		"TOKAMAK_GATEWAY_RL_ANON_IP_RPM":          "gateway",
		"TOKAMAK_GATEWAY_RL_AUTHFAIL_IP_RPM":      "gateway",
		"TOKAMAK_GATEWAY_RL_KEY_INFERENCE_RPM":    "gateway",
		"TOKAMAK_GATEWAY_RL_KEY_INFERENCE_BURST":  "gateway",
		"TOKAMAK_GATEWAY_RL_KEY_MANAGEMENT_RPM":   "gateway",
		"TOKAMAK_GATEWAY_RL_SESSION_RPM":          "gateway",
		"TOKAMAK_GATEWAY_RL_ORG_RPM":              "gateway",
		"TOKAMAK_GATEWAY_RL_BILLING_MUTATION_RPM": "gateway",
		"TOKAMAK_GATEWAY_RL_INGEST_KEY_RPM":       "gateway",
		"TOKAMAK_GATEWAY_MAX_INFLIGHT":            "gateway",
		"TOKAMAK_GATEWAY_MAX_INFLIGHT_INFERENCE":  "gateway",
	}

	runtimes := map[string]string{}
	for _, e := range configenv.ReadCatalog().Entries {
		if e.Service == "core" || e.Sensitive {
			continue
		}
		runtimes[e.Runtime] = e.Service
	}
	for runtime, entry := range peerEditable {
		svc, ok := runtimes[runtime]
		if !ok {
			t.Errorf("peerEditable references %s, which is not an exposable non-core catalog runtime name", runtime)
			continue
		}
		if want, pinned := golden[runtime]; !pinned {
			t.Errorf("peer key %s (%s) is not pinned: enumerate it here after reviewing the delivery path", runtime, svc)
		} else if want != svc {
			t.Errorf("peer key %s moved from service %q to %q", runtime, want, svc)
		}
		// A hot label promises the owning binary re-reads the value per use.
		// Nothing in core can check that, so the pin is the review record.
		if entry.Reload != ReloadHot && entry.Reload != ReloadRestart {
			t.Errorf("peer key %s has no reload class", runtime)
		}
	}
	for runtime := range golden {
		if _, ok := peerEditable[runtime]; !ok {
			t.Errorf("pinned peer key %s is no longer editable — drop it here after review", runtime)
		}
	}
}

// TestPeerEditableEntriesAreEditableAndHot asserts the build wires the peer
// allowlist into the editable registry rather than the read-only one.
func TestPeerEditableEntriesAreEditableAndHot(t *testing.T) {
	found := 0
	for _, r := range Registry {
		if r.Service == "core" {
			continue
		}
		pe, ok := peerEditable[r.ConfigKey]
		if !ok {
			t.Fatalf("editable peer entry %s is not in peerEditable", r.ConfigKey)
		}
		if r.ConfigKey != r.RuntimeName {
			t.Fatalf("peer entry %s must be keyed by its runtime name, got %s", r.RuntimeName, r.ConfigKey)
		}
		if r.Reload != pe.Reload || r.Category != pe.Category || r.Description != pe.Description {
			t.Fatalf("peer entry %s did not take its overlay metadata: %+v", r.ConfigKey, r)
		}
		found++
	}
	if found != len(peerEditable) {
		t.Fatalf("expected %d editable peer entries, got %d", len(peerEditable), found)
	}
	for _, r := range ReadOnlyRegistry {
		if _, ok := peerEditable[r.ConfigKey]; ok {
			t.Fatalf("peer key %s is both editable and read-only", r.ConfigKey)
		}
	}
}

// The settings a peer uses to FETCH its settings must not themselves be
// settable from the console. Disabling the poller, or stretching its interval,
// would be the last instruction the gateway ever accepted through that path —
// the console would keep showing edits that could no longer be delivered, and
// the only way back would be the redeploy this whole feature exists to avoid.
// Delivery plumbing stays deployment-owned.
func TestRuntimeConfigPlumbingIsNotEditable(t *testing.T) {
	for _, runtime := range []string{
		"TOKAMAK_GATEWAY_RUNTIME_CONFIG_ENABLED",
		"TOKAMAK_GATEWAY_RUNTIME_CONFIG_POLL_INTERVAL",
	} {
		if _, ok := peerEditable[runtime]; ok {
			t.Errorf("%s governs the delivery path itself and must stay read-only", runtime)
		}
	}
}

// TestOverlayReferencesExistingKeys keeps every hand-maintained name in the
// overlay anchored to a real, exposable catalog key.
func TestOverlayReferencesExistingKeys(t *testing.T) {
	coreKeys := map[string]bool{}
	for _, e := range configenv.ReadCatalog().Entries {
		if e.Service == "core" {
			coreKeys[e.Key] = true
		}
	}
	for name, group := range map[string]map[string]bool{
		"hiddenNames":        hiddenNames,
		"readonlyNames":      readonlyNames,
		"editableExceptions": editableExceptions,
		"hotKeys":            hotKeys,
		"maskedDisplay":      maskedDisplay,
	} {
		for k := range group {
			if !coreKeys[k] {
				t.Errorf("%s references %s, which is not a core catalog key", name, k)
			}
		}
	}
	for k := range overlay {
		if !coreKeys[k] {
			t.Errorf("overlay references %s, which is not a core catalog key", k)
		}
	}
}

// TestRegistryExposesNoForbiddenOrSensitiveKey asserts the built registries
// never leak an excluded key, in either the editable or the read-only list.
func TestRegistryExposesNoForbiddenOrSensitiveKey(t *testing.T) {
	cat := configenv.ReadCatalog()
	sensitive := map[string]bool{}
	forbidden := map[string]bool{}
	for _, e := range cat.Entries {
		if e.Sensitive {
			sensitive[e.Service+"/"+e.Key] = true
		}
	}
	for svc, keys := range cat.Forbidden {
		for _, k := range keys {
			forbidden[svc+"/"+k] = true
		}
	}
	retired := map[string]bool{}
	for _, k := range RetiredKeys {
		retired[k] = true
	}

	check := func(list []RegistryEntry, name string) {
		for _, r := range list {
			// non-core rows carry the runtime name in ConfigKey; recover the
			// catalog key for the lookups
			key := r.ConfigKey
			if r.Service != "core" {
				key = ""
				for _, e := range cat.Entries {
					if e.Service == r.Service && e.Runtime == r.RuntimeName {
						key = e.Key
						break
					}
				}
			}
			if sensitive[r.Service+"/"+key] {
				t.Errorf("%s exposes sensitive key %s/%s", name, r.Service, key)
			}
			if forbidden[r.Service+"/"+key] {
				t.Errorf("%s exposes forbidden key %s/%s", name, r.Service, key)
			}
			if r.Service == "core" && retired[key] {
				t.Errorf("%s exposes retired key %s", name, key)
			}
			if r.Service == "core" && classifyCore(key) == classHidden {
				t.Errorf("%s exposes hidden key %s", name, key)
			}
		}
	}
	check(Registry, "Registry")
	check(ReadOnlyRegistry, "ReadOnlyRegistry")

	for _, r := range Registry {
		if !r.Editable {
			t.Errorf("Registry entry %s is not editable", r.ConfigKey)
		}
		if r.Reload != ReloadHot && r.Reload != ReloadRestart {
			t.Errorf("Registry entry %s has no reload class", r.ConfigKey)
		}
	}
	for _, r := range ReadOnlyRegistry {
		if r.Editable {
			t.Errorf("ReadOnlyRegistry entry %s is editable", r.ConfigKey)
		}
	}
}

// The three live stream settings refuse values that would take effect at once
// and hurt: a keep-alive in a tight loop, an idle timeout that cuts every
// non-streaming answer, an early-commit window so short that ordinary errors
// lose their real status (or so long the edge cuts first). Zero (off) is
// always accepted.
func TestStreamSettingsAreBounded(t *testing.T) {
	for key, cases := range map[string]map[string]bool{
		"STREAM_KEEPALIVE_INTERVAL": {"0": true, "0s": true, "1s": true, "15s": true, "5m": true, "1ms": false, "10m": false, "-1s": false, "soon": false},
		"STREAM_IDLE_TIMEOUT":       {"0": true, "30s": true, "300s": true, "1h": true, "1s": false, "2h": false, "-5m": false},
		"STREAM_EARLY_COMMIT_AFTER": {"0": true, "10s": true, "30s": true, "90s": true, "5s": false, "2m": false, "-1s": false},
	} {
		validate := overlay[key].Validate
		if validate == nil {
			t.Fatalf("%s has no validator", key)
		}
		for value, ok := range cases {
			if err := validate(value); (err == nil) != ok {
				t.Errorf("%s=%q: accepted=%v, want %v (%v)", key, value, err == nil, ok, err)
			}
		}
	}
}
