package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tokamak/billing/internal/domain/billing"
	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

const testKeyID = "billing-test-key"

// jwksFixture serves a gateway-shaped JWKS document for one Ed25519 key
// and returns the private half so tests can mint tokens the router will
// actually verify.
func jwksFixture(t *testing.T) (jwksURL string, priv ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{
		"keys": []map[string]string{{
			"kid": testKeyID,
			"kty": "OKP",
			"crv": "Ed25519",
			"alg": "EdDSA",
			"use": "sig",
			"x":   base64.RawURLEncoding.EncodeToString(pub),
		}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(doc); err != nil {
			t.Errorf("encode jwks: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/.well-known/tokamak-authz-jwks.json", priv
}

func mintToken(t *testing.T, priv ed25519.PrivateKey, audience, purpose string) string {
	t.Helper()
	now := time.Now()
	claims := pkgdelegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   "42",
			Audience:  jwt.ClaimStrings{audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(60 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
		TokamakPrincipalType:           pkgdelegation.PrincipalUser,
		TokamakPrincipalEmail:          "dev@tokamak.local",
		TokamakPrincipalOrganizationID: 7,
		TokamakDelegationPurpose:       purpose,
		TokamakDelegationPermissions:   []string{"org.billing.view"},
		TokamakSnapshotVersion:         1,
		TokamakRequestID:               "req-1",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = testKeyID
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func newTestRouter(t *testing.T, jwksURL string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// No Redis revocation set exists yet; the verifier fails closed
	// without an explicit dev/CI opt-in.
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")
	router, err := NewRouter(context.Background(), Config{
		DelegationJWKSURL:  jwksURL,
		DelegationAudience: contract.AudienceBilling,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return router
}

func do(t *testing.T, router *gin.Engine, method, path, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	router.ServeHTTP(rr, req)
	return rr
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg := LoadConfig()
	if cfg.HTTPPort != 8093 {
		t.Errorf("HTTPPort = %d, want 8093", cfg.HTTPPort)
	}
	if cfg.MetricsPort != 9094 {
		t.Errorf("MetricsPort = %d, want 9094", cfg.MetricsPort)
	}
	if cfg.DBSchema != billingdatabase.DefaultSchema {
		t.Errorf("DBSchema = %q, want %q", cfg.DBSchema, billingdatabase.DefaultSchema)
	}
	if cfg.DelegationAudience != contract.AudienceBilling {
		t.Errorf("DelegationAudience = %q, want %q", cfg.DelegationAudience, contract.AudienceBilling)
	}
}

// TestConfigValidateRequiresDSN pins the fail-closed boot contract: unlike
// auth (which has a DB-less core-compat mode), billing has no meaningful
// DB-less mode, so a missing DSN must stop the process rather than start a
// service that can only answer wrongly. Run() turns this error into
// log.Fatal; the check is factored out so it is testable.
func TestConfigValidateRequiresDSN(t *testing.T) {
	if err := (Config{}).validate(); err == nil {
		t.Fatal("expected an empty DSN to be rejected at boot")
	}
	if err := (Config{DBDSN: "   "}).validate(); err == nil {
		t.Fatal("expected a whitespace-only DSN to be rejected at boot")
	}
	if err := (Config{
		DBDSN:     "postgres://u:p@h:5432/db",
		Retention: billing.DefaultRetentionPolicy(),
		Status:    billing.DefaultStatusPolicy(),
	}).validate(); err != nil {
		t.Fatalf("a configured DSN must validate, got %v", err)
	}
}

// TestConfigValidateRejectsInvertedRetention pins ADR-0001 AZ-I10:
// tombstone_retention >= replay_horizon MUST hold at all times, including
// immediately after a configuration change, and lowering it below the horizon
// MUST be rejected AT BOOT.
//
// The inequality is the load-bearing one and it is easy to get wrong. If a
// tombstone is reaped while its charge_event_id is still inside the replay
// horizon, a delayed Authorize creates a NEW authorization over an operation
// that was already compensated — so cancel silently stops being a complete
// compensation, and nothing at request time can detect it.
func TestConfigValidateRejectsInvertedRetention(t *testing.T) {
	bad := billing.DefaultRetentionPolicy()
	bad.TombstoneRetention = bad.ReplayHorizon - time.Hour
	err := (Config{
		DBDSN:     "postgres://u:p@h:5432/db",
		Retention: bad,
		Status:    billing.DefaultStatusPolicy(),
	}).validate()
	if err == nil {
		t.Fatal("expected a tombstone retention below the replay horizon to be rejected at boot (AZ-I10)")
	}
	if !strings.Contains(err.Error(), "invalid_retention_policy") {
		t.Fatalf("error %q should name the retention policy", err)
	}
}

// TestConfigValidateRejectsAnOverlongStatusLease pins AZ-35 at boot.
//
// A lease that outlives the activation entry it was issued alongside is refused
// by every core in the fleet, so the production symptom is "every free-model
// request 503s" and the cause is one environment variable. That belongs at boot,
// where an operator sees it, and not in a per-request log line nobody reads.
func TestConfigValidateRejectsAnOverlongStatusLease(t *testing.T) {
	bad := billing.DefaultStatusPolicy()
	bad.LeaseTTL = bad.ActivationTTL + time.Second
	err := (Config{
		DBDSN:     "postgres://u:p@h:5432/db",
		Retention: billing.DefaultRetentionPolicy(),
		Status:    bad,
	}).validate()
	if err == nil {
		t.Fatal("expected a lease longer than its activation entry to be rejected at boot (AZ-35)")
	}
	if !strings.Contains(err.Error(), "AZ-35") {
		t.Fatalf("error %q should name the rule it enforces", err)
	}
}

// TestStatusSecondsRefuseAnUnrepresentableValue pins the range check that has to
// happen BEFORE the multiply.
//
// `time.Duration(n) * time.Second` wraps silently, and the wrap is worse than a
// large value would have been: 18446744134 seconds becomes about 60.29s, which
// then satisfies every inequality Validate checks while publishing an entry with
// a couple of hundred milliseconds of headroom past the consumer's skew, and
// fractional timestamps on a wire that carries whole seconds. A configuration
// error that produces a plausible-looking working deployment is the one shape a
// boot check cannot catch afterwards.
func TestStatusSecondsRefuseAnUnrepresentableValue(t *testing.T) {
	const wrapsToAboutAMinute = "18446744134"
	t.Setenv("TOKAMAK_BILLING_ACTIVATION_TTL_SECONDS", wrapsToAboutAMinute)

	cfg := LoadConfig()
	if cfg.Status.ActivationTTL != billing.OutOfRangeTTL {
		t.Fatalf("activation TTL = %s; an unrepresentable value must be poisoned, not wrapped "+
			"(it wraps to ~60.29s, which passes every inequality)", cfg.Status.ActivationTTL)
	}
	err := (Config{
		DBDSN:     "postgres://u:p@h:5432/db",
		Retention: billing.DefaultRetentionPolicy(),
		Status:    cfg.Status,
	}).validate()
	if err == nil {
		t.Fatal("an unrepresentable TTL must be refused at boot")
	}
	if !strings.Contains(err.Error(), "whole-second duration") {
		t.Fatalf("error %q should say the value is not representable, not that it is negative", err)
	}
}

// TestLoadConfigStatusDefaults pins that an unconfigured process publishes the
// pair that fits core's own defaults, so the check above is never reached by
// accident.
func TestLoadConfigStatusDefaults(t *testing.T) {
	cfg := LoadConfig()
	if cfg.Status != billing.DefaultStatusPolicy() {
		t.Fatalf("Status = %+v, want %+v", cfg.Status, billing.DefaultStatusPolicy())
	}
	if err := cfg.Status.Validate(); err != nil {
		t.Fatalf("the default pair must validate: %v", err)
	}
}

// TestLoadConfigRetentionDefaults pins that the recommended AZ-11 windows are
// what an unconfigured process boots with, so the fail-closed check above is
// never reached by accident.
func TestLoadConfigRetentionDefaults(t *testing.T) {
	cfg := LoadConfig()
	want := billing.DefaultRetentionPolicy()
	if cfg.Retention.ReplayHorizon != want.ReplayHorizon {
		t.Errorf("ReplayHorizon = %v, want %v", cfg.Retention.ReplayHorizon, want.ReplayHorizon)
	}
	if cfg.Retention.TombstoneRetention != want.TombstoneRetention {
		t.Errorf("TombstoneRetention = %v, want %v", cfg.Retention.TombstoneRetention, want.TombstoneRetention)
	}
	if err := cfg.Retention.Validate(); err != nil {
		t.Fatalf("the default retention policy must be valid: %v", err)
	}
}

func TestHealthzNeedsNoCredential(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	router := newTestRouter(t, jwksURL)
	rr := do(t, router, http.MethodGet, "/healthz", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
}

// TestHealthzIsLivenessNotReadiness pins the split: /healthz must stay 200
// even with no usable database (the process is alive; restarting it would
// not help), while /readyz must refuse to take traffic. The test router
// carries no DSN at all, which is the strictest version of "no database".
func TestHealthzIsLivenessNotReadiness(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	router := newTestRouter(t, jwksURL)

	if rr := do(t, router, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200 — liveness must not depend on the DB", rr.Code)
	}
	rr := do(t, router, http.MethodGet, "/readyz", "")
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503 with no billing DSN (body=%s)", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "not_ready") {
		t.Errorf("/readyz body = %s, want a not_ready status", rr.Body.String())
	}
}

// TestReadyzFailsOnUnreachableDSN pins that readiness is a real check, not
// a config-presence check: a configured but dead database is not ready.
func TestReadyzFailsOnUnreachableDSN(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")
	jwksURL, _ := jwksFixture(t)
	router, err := NewRouter(context.Background(), Config{
		DBDSN:              "postgres://user:pass@127.0.0.1:1/db?sslmode=disable&connect_timeout=1",
		DBSchema:           billingdatabase.DefaultSchema,
		DelegationJWKSURL:  jwksURL,
		DelegationAudience: contract.AudienceBilling,
	}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	if rr := do(t, router, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", rr.Code)
	}
	if rr := do(t, router, http.MethodGet, "/readyz", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503 for an unreachable DSN (body=%s)", rr.Code, rr.Body.String())
	}
}

func TestBillingPingRejectsMissingCredential(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	router := newTestRouter(t, jwksURL)
	rr := do(t, router, http.MethodGet, "/v1/billing/ping", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/billing/ping without a token = %d, want 401", rr.Code)
	}
}

func TestBillingPingAcceptsGatewayJWT(t *testing.T) {
	jwksURL, priv := jwksFixture(t)
	router := newTestRouter(t, jwksURL)
	token := mintToken(t, priv, contract.AudienceBilling, contract.PurposeBillingAccess)
	rr := do(t, router, http.MethodGet, "/v1/billing/ping", token)
	if rr.Code != http.StatusOK {
		t.Fatalf("/v1/billing/ping = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
	if !body.OK {
		t.Fatalf("body = %s, want {\"ok\":true}", rr.Body.String())
	}
}

// TestBillingPingRejectsForeignEnvelope pins the audience/purpose pinning:
// a token the gateway minted for another service must not open billing.
func TestBillingPingRejectsForeignEnvelope(t *testing.T) {
	cases := []struct {
		name              string
		audience, purpose string
	}{
		{"core audience", contract.AudienceCore, contract.PurposeBillingAccess},
		{"core purpose", contract.AudienceBilling, contract.PurposeCoreAccess},
		{"both wrong", contract.AudienceCore, contract.PurposeCoreAccess},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jwksURL, priv := jwksFixture(t)
			router := newTestRouter(t, jwksURL)
			token := mintToken(t, priv, tc.audience, tc.purpose)
			rr := do(t, router, http.MethodGet, "/v1/billing/ping", token)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("aud=%s purpose=%s: got %d, want 401", tc.audience, tc.purpose, rr.Code)
			}
		})
	}
}

func TestBillingPingRejectsForeignSigningKey(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	router := newTestRouter(t, jwksURL)
	_, attacker, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	token := mintToken(t, attacker, contract.AudienceBilling, contract.PurposeBillingAccess)
	rr := do(t, router, http.MethodGet, "/v1/billing/ping", token)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("foreign signing key: got %d, want 401", rr.Code)
	}
}

// TestRouterWithoutJWKSHasNoAuthenticatedSurface pins the fail-closed
// contract: with no way to verify gateway tokens, /v1/billing must not
// exist at all rather than serve unauthenticated.
func TestRouterWithoutJWKSHasNoAuthenticatedSurface(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router, err := NewRouter(context.Background(), Config{}, nil)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	if rr := do(t, router, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", rr.Code)
	}
	if rr := do(t, router, http.MethodGet, "/v1/billing/ping", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("/v1/billing/ping = %d, want 404 (route must not be registered)", rr.Code)
	}
}

func TestNewRouterRejectsBlankAudience(t *testing.T) {
	gin.SetMode(gin.TestMode)
	jwksURL, _ := jwksFixture(t)
	if _, err := NewRouter(context.Background(), Config{
		DelegationJWKSURL:  jwksURL,
		DelegationAudience: "   ",
	}, nil); err == nil {
		t.Fatal("expected NewRouter to refuse a blank accepted audience")
	}
}

// TestServeDrainsOnContextCancel pins the graceful-shutdown path: serve
// returns cleanly once the process context is cancelled.
func TestServeDrainsOnContextCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, router, listener) }()

	url := fmt.Sprintf("http://%s/healthz", listener.Addr().String())
	if err := waitForOK(url); err != nil {
		cancel()
		t.Fatalf("server never came up: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v, want nil after graceful shutdown", err)
		}
	case <-time.After(shutdownGracePeriod + 5*time.Second):
		t.Fatal("serve did not return after context cancellation")
	}
}

func waitForOK(url string) error {
	var lastErr error
	for i := 0; i < 50; i++ {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return lastErr
}
