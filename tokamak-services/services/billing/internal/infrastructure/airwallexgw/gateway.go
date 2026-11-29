// Package airwallexgw is the Airwallex adapter: the second implementation of
// billing.PaymentProvider (docs/plans/multi-provider-billing.md §5).
//
// # No SDK
//
// Airwallex publishes no Go SDK, so this package is hand-written over net/http
// and encoding/json — and that is the whole of its third-party surface. Every
// money field is decoded with `Decoder.UseNumber()` into `json.Number`, parsed
// exact-or-error by `money.Parse`, and bridged to integer minor units by
// `money.ToMinorExact`; every outbound amount is rendered by integer arithmetic
// (amount.go). No `float64` touches a money field anywhere in this package
// (MP-9).
//
// # What is different from Stripe, and where each difference lives
//
//   - Authentication is a LOGIN that mints a ~30-minute bearer token
//     (`x-client-id` + `x-api-key` → `token`, `expires_at`). The token is cached
//     and refreshed single-flight before it expires; a 401 mid-call re-logs-in
//     once and retries once.
//   - Keys carry NO BAND. The environment (`demo` | `prod`) is configuration,
//     asserted against the deployment band at boot (MP-8, MP-12), and the one
//     login at boot is what proves the key belongs to the declared environment:
//     a 401/403 is a configuration error and REFUSES BOOT, a network error or 5xx
//     registers the adapter as UNAVAILABLE and retries in the background.
//   - Idempotency is a BODY FIELD, `request_id`, at most 64 characters, with an
//     UNDOCUMENTED retention (plan §10 Q1). The adapter derives a 61-character
//     key FROM the persisted key (never from the body) and declares a zero
//     retention window, so the service never re-drives a money-moving create
//     automatically: it parks (MP-10).
//   - Amounts are DECIMAL MAJOR units (amount.go).
//   - There is no hosted session object. The browser launches the hosted page
//     from a PaymentIntent (`HostedLaunch{IntentID, ClientSecret}`) and the
//     payment intent is the authoritative read for every deposit.
//   - A saved-card charge is CREATE then CONFIRM (MP-15).
//   - Webhooks are HMAC-SHA256 over `x-timestamp ‖ body`, carry NO livemode,
//     and retry for ~3 days with a stable `id` (webhook.go).
//   - The payment intent OUTLIVES a failed attempt, so no failure event may
//     terminalise a deposit: they request a re-read (MP-16).
//
// Everything the plan could not confirm from Airwallex's documentation is a
// numbered question in its §10, and nothing here enables money behaviour on an
// unconfirmed fact: PRE-CHARGEBACK ACCEPTED/EXPIRED/LOST is left unmapped (a
// recorded refusal), `SaveForFutureUse` is refused, the settlement id stays
// empty, and the hosted-page return parameter and origins are the web app's Q3.
package airwallexgw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Environment is Airwallex's sandbox / production split. Keys carry no band, so
// the environment is DECLARED and checked against the deployment band.
type Environment string

const (
	EnvDemo Environment = "demo"
	EnvProd Environment = "prod"
)

// Base URLs, per Airwallex's API reference (plan §4 [doc]).
const (
	demoBaseURL = "https://api-demo.airwallex.com"
	prodBaseURL = "https://api.airwallex.com"
)

// ParseEnvironment accepts the two spellings and nothing else; there is
// deliberately no default in either direction.
func ParseEnvironment(s string) (Environment, error) {
	switch Environment(strings.ToLower(strings.TrimSpace(s))) {
	case EnvDemo:
		return EnvDemo, nil
	case EnvProd:
		return EnvProd, nil
	case "":
		return "", errors.New("airwallexgw: TOKAMAK_BILLING_AIRWALLEX_ENV is required with an Airwallex key and has no default")
	}
	return "", fmt.Errorf("airwallexgw: unknown environment %q: expected \"demo\" or \"prod\"", s)
}

// ErrBandMismatch is the boot failure for an environment that disagrees with the
// deployment band.
var ErrBandMismatch = errors.New("the deployment band disagrees with the Airwallex environment")

// Config configures the adapter.
type Config struct {
	ClientID string
	APIKey   string
	// Env is the declared Airwallex environment. REQUIRED. `prod` ⇔ the `live`
	// band, or [New] refuses (MP-8, MP-12).
	Env Environment
	// Live is the deployment band as a boolean: true for `live`.
	Live bool
	// BaseURL overrides the API base, for `scripts/dev/fakeairwallex`. REFUSED on
	// the live band exactly as Stripe's is: a live credential talking to something
	// that is not Airwallex has one meaning and no legitimate use.
	BaseURL string
	// WebhookSecret is the subscription's HMAC secret. Empty leaves the webhook
	// unmounted (presence gates mounting).
	WebhookSecret string
	// IdempotencyWindow is the retention this deployment ASSERTS for `request_id`
	// (TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS). Default ZERO = unknown
	// = park, never re-drive (MP-10, plan §10 Q1).
	IdempotencyWindow time.Duration
	// Currency is the deployment's configured currency; its ISO 4217 exponent is
	// resolved at boot so an unknown currency is a boot failure rather than a
	// per-purchase refusal (plan §5.4).
	Currency string
	// HTTPClient is injected by tests. Nil uses a client with a 20 s timeout.
	HTTPClient *http.Client
	Now        func() time.Time
	// BootTimeout bounds the one login at boot. Zero takes 10 s.
	BootTimeout time.Duration
	// RetryContext bounds the background availability retry started when the
	// provider is unreachable at boot. Nil uses context.Background().
	RetryContext context.Context
}

// Gateway implements billing.PaymentProvider over Airwallex's HTTP API.
type Gateway struct {
	cfg Config
	// activatedAt is when this adapter was constructed; the dispute discovery
	// pass starts its first watermark here (plan §5.7).
	activatedAt time.Time
	baseURL     string
	http        *http.Client
	now         func() time.Time

	// token state, guarded by mu. refreshing is the single-flight latch.
	mu         sync.Mutex
	token      string
	expiresAt  time.Time
	refreshing bool
	refreshed  chan struct{}

	// available is MP-12's registry state: false while the provider was
	// unreachable at boot and the background retry has not succeeded.
	availMu   sync.RWMutex
	available bool
}

// tokenRefreshLead is how long before `expires_at` the token is refreshed.
const tokenRefreshLead = 2 * time.Minute

// New builds the adapter, refusing every configuration that could charge the
// wrong band, and performs the one boot login (MP-12).
func New(cfg Config) (*Gateway, error) {
	if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("airwallexgw: TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID and _API_KEY are both required")
	}
	if cfg.Env != EnvDemo && cfg.Env != EnvProd {
		return nil, errors.New("airwallexgw: TOKAMAK_BILLING_AIRWALLEX_ENV must be \"demo\" or \"prod\"")
	}
	// MP-8 / MP-12: prod ⇔ live, both directions fatal, with the consequence
	// spelled out because "mismatch" alone tells an operator nothing.
	if cfg.Env == EnvProd && !cfg.Live {
		return nil, fmt.Errorf("%w: a test deployment with the prod environment charges real customers", ErrBandMismatch)
	}
	if cfg.Env == EnvDemo && cfg.Live {
		return nil, fmt.Errorf("%w: a live deployment with the demo environment records revenue that does not exist", ErrBandMismatch)
	}
	if strings.TrimSpace(cfg.BaseURL) != "" && cfg.Live {
		return nil, errors.New("airwallexgw: the API base URL may not be overridden on the live band; " +
			"a live credential must talk to Airwallex")
	}
	_, ok := CurrencyScale(cfg.Currency)
	if !ok {
		return nil, fmt.Errorf("airwallexgw: currency %q has no ISO 4217 exponent in this adapter's table; "+
			"refusing to guess a minor unit for money", cfg.Currency)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = demoBaseURL
		if cfg.Env == EnvProd {
			base = prodBaseURL
		}
	}
	// NO REDIRECTS, on the injected client too: the login carries the credential
	// in custom headers Go's redirect policy does not strip, so a cross-origin
	// 30x from anything in the path would forward x-client-id / x-api-key to the
	// redirect target. A provider API never legitimately redirects.
	client := cfg.HTTPClient
	if client != nil {
		c := *client
		c.CheckRedirect = refuseRedirect
		client = &c
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: refuseRedirect}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if cfg.IdempotencyWindow < 0 {
		cfg.IdempotencyWindow = 0
	}
	g := &Gateway{cfg: cfg, baseURL: base, http: client, now: nowFn, activatedAt: nowFn()}

	// The ONE login at boot. Its outcome is what distinguishes a configuration
	// error from an outage (MP-12): a rejected credential can only mean the key
	// does not belong to the declared environment, and that refuses boot; a
	// provider that cannot be reached registers the adapter as unavailable and
	// retries in the background while every other provider keeps serving.
	timeout := cfg.BootTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := g.login(ctx); err != nil {
		var pe *billing.ProtocolError
		if errors.As(err, &pe) && pe.Terminal {
			return nil, fmt.Errorf("airwallexgw: the configured credential was rejected by the %s environment; "+
				"refusing to boot: %w", cfg.Env, err)
		}
		log.Error().Err(err).Str("env", string(cfg.Env)).
			Msg("airwallexgw: Airwallex is unreachable at boot; the adapter is registered as UNAVAILABLE and " +
				"its purchase surface answers 503 until a background login succeeds")
		g.setAvailable(false)
		go g.retryLogin(cfg.RetryContext)
		return g, nil
	}
	g.setAvailable(true)
	return g, nil
}

// ── the port's declarations ─────────────────────────────────────────────────

// Name is the registry key (MP-1).
func (g *Gateway) Name() billing.ProviderName { return billing.ProviderAirwallex }

// Capabilities declares what Airwallex can do (plan §5.9). Every flag is the
// inverse of Stripe's, which is the point of declaring them; nothing in the
// service branches on Name().
func (g *Gateway) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{
		HostedSessions:          false,
		ServerMintedCheckoutURL: false,
		ProviderReceiptURL:      false,
		ProviderDefaultCard:     false,
		LivemodeOnEvents:        false,
		FundsWithdrawnEvents:    false,
		SettlementID:            false, // Q5
		SeparateConfirm:         true,
		DisputeListingByTime:    true,
		SaveCardDuringPayment:   false, // Q4
		PausableCards:           true,
	}
}

// IdempotencyPolicy: `request_id` is at most 64 characters and its retention is
// undocumented (Q1). Zero retention means the service parks a money-moving
// create on the first ambiguous failure rather than re-driving it (MP-10).
func (g *Gateway) IdempotencyPolicy() billing.IdempotencyPolicy {
	return billing.IdempotencyPolicy{MaxKeyLen: 64, RetentionWindow: g.cfg.IdempotencyWindow}
}

// Livemode is the configured environment (MP-8): `prod` is live money.
func (g *Gateway) Livemode() bool { return g.cfg.Env == EnvProd }

// Available is MP-12's registry hook.
func (g *Gateway) Available() bool {
	g.availMu.RLock()
	defer g.availMu.RUnlock()
	return g.available
}

func (g *Gateway) setAvailable(v bool) {
	g.availMu.Lock()
	g.available = v
	g.availMu.Unlock()
}

// WebhookConfigured reports whether a signing secret is present.
func (g *Gateway) WebhookConfigured() bool { return strings.TrimSpace(g.cfg.WebhookSecret) != "" }

// Environment exposes the declared environment, for the client config.
func (g *Gateway) Environment() Environment { return g.cfg.Env }

// DerivedIdempotencyKey is MP-10's fixed-length key: `awx1-` + the first 56 hex
// characters of SHA-256 over the PERSISTED key (61 characters, under the
// 64-character limit). Computed from the key alone, never from the body, so a
// re-drive presents the identical `request_id` for the identical body; the
// service persists the derived value so an operator can search Airwallex by it.
func (g *Gateway) DerivedIdempotencyKey(persisted string) string {
	return DerivedRequestID(persisted)
}

// DerivedRequestID is [Gateway.DerivedIdempotencyKey] as a function, for tests
// and the dev fake.
func DerivedRequestID(persisted string) string {
	sum := sha256.Sum256([]byte(persisted))
	return "awx1-" + hex.EncodeToString(sum[:])[:56]
}

// ── the token client ────────────────────────────────────────────────────────

type loginResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// login mints a bearer token. A 401/403 is a TERMINAL protocol error (the
// credential does not belong to this environment); anything else is retryable.
func (g *Gateway) login(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+"/api/v1/authentication/login", nil)
	if err != nil {
		return billing.ErrInternal("airwallexgw: build login request", err)
	}
	req.Header.Set("x-client-id", g.cfg.ClientID)
	req.Header.Set("x-api-key", g.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return providerError("login", 0, nil, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &billing.ProtocolError{
			Code: billing.CodeProviderUnavailable, Status: http.StatusBadGateway,
			Message: "airwallex rejected the configured credential (HTTP " + fmt.Sprint(resp.StatusCode) + ")",
			Rule:    "MP-12", Terminal: true,
		}
	}
	if resp.StatusCode/100 != 2 {
		return providerError("login", resp.StatusCode, body, nil)
	}
	var out loginResponse
	if err := decodeJSON(body, &out); err != nil {
		return providerError("login", resp.StatusCode, body, err)
	}
	if strings.TrimSpace(out.Token) == "" {
		return providerError("login", resp.StatusCode, body, errors.New("no token in the login response"))
	}
	expires, perr := parseAirwallexTime(out.ExpiresAt)
	if perr != nil {
		// A token with no readable expiry is refreshed on the conservative side.
		expires = g.now().Add(10 * time.Minute)
	}
	g.mu.Lock()
	g.token, g.expiresAt = out.Token, expires
	g.mu.Unlock()
	return nil
}

// retryLogin is the background half of MP-12: capped exponential backoff until
// the provider answers, then the adapter is available.
func (g *Gateway) retryLogin(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	delay := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := g.login(lctx)
		cancel()
		if err == nil {
			g.setAvailable(true)
			log.Warn().Msg("airwallexgw: Airwallex became reachable; the adapter is available")
			return
		}
		var pe *billing.ProtocolError
		if errors.As(err, &pe) && pe.Terminal {
			// The credential is now REJECTED. This cannot be waited out and the
			// process has already booted, so it stays unavailable and pages.
			log.Error().Err(err).Msg("PAGE: airwallexgw: the configured credential is rejected; the adapter stays unavailable")
			return
		}
		log.Warn().Err(err).Dur("next_retry", delay).Msg("airwallexgw: login retry failed")
		if delay < 5*time.Minute {
			delay *= 2
		}
	}
}

// bearer returns a valid token, refreshing single-flight before expiry.
func (g *Gateway) bearer(ctx context.Context) (string, error) {
	g.mu.Lock()
	if g.token != "" && g.now().Before(g.expiresAt.Add(-tokenRefreshLead)) {
		tok := g.token
		g.mu.Unlock()
		return tok, nil
	}
	if g.refreshing {
		ch := g.refreshed
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		g.mu.Lock()
		tok := g.token
		g.mu.Unlock()
		if tok == "" {
			return "", billing.ErrUnavailable("airwallexgw: token refresh failed")
		}
		return tok, nil
	}
	g.refreshing = true
	g.refreshed = make(chan struct{})
	g.mu.Unlock()
	err := g.login(ctx)
	g.mu.Lock()
	g.refreshing = false
	close(g.refreshed)
	tok := g.token
	g.mu.Unlock()
	if err != nil {
		return "", err
	}
	return tok, nil
}

// ── the HTTP call ────────────────────────────────────────────────────────────

// call performs one authenticated request. A 401 mid-call re-logs-in once and
// retries once; every other non-2xx is classified by providerError.
func (g *Gateway) call(ctx context.Context, op, method, path string, body any, out any) error {
	if !g.Available() {
		return billing.ErrProviderUnavailable(billing.ProviderAirwallex)
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return billing.ErrInternal("airwallexgw: encode "+op, err)
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := g.bearer(ctx)
		if err != nil {
			return err
		}
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, g.baseURL+path, reader)
		if err != nil {
			return billing.ErrInternal("airwallexgw: build "+op, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := g.http.Do(req)
		if err != nil {
			return providerError(op, 0, nil, err)
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			// The token expired under us (or was revoked): re-login once.
			g.mu.Lock()
			g.token, g.expiresAt = "", time.Time{}
			g.mu.Unlock()
			continue
		}
		if resp.StatusCode/100 != 2 {
			return providerError(op, resp.StatusCode, respBody, nil)
		}
		if out == nil {
			return nil
		}
		if err := decodeJSON(respBody, out); err != nil {
			return providerError(op, resp.StatusCode, respBody, err)
		}
		return nil
	}
	return providerError(op, http.StatusUnauthorized, nil, errors.New("re-login did not clear a 401"))
}

// decodeJSON decodes with UseNumber so every money field arrives as a
// json.Number and never as a float64 (MP-9).
func decodeJSON(body []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	return dec.Decode(out)
}

// apiError is Airwallex's error envelope.
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Source  string `json:"source"`
}

// providerAPIError retains machine-readable provider data while unwrapping to
// the ordinary billing protocol error at the HTTP and retry boundaries.
type providerAPIError struct {
	code string
	err  error
}

func (e *providerAPIError) Error() string { return e.err.Error() }
func (e *providerAPIError) Unwrap() error { return e.err }

// One budget spans every page and supporting read, even for background callers.
const providerReadTimeout = 20 * time.Second

// providerError classifies a failure: a 4xx (other than 429) is a request that
// will fail identically forever and is TERMINAL; a 5xx, a 429 or a transport
// error is retryable. Same shape and reasoning as the Stripe adapter's.
func providerError(op string, status int, body []byte, cause error) error {
	var ae apiError
	if len(body) > 0 {
		_ = json.Unmarshal(body, &ae)
	}
	detail := ae.Code
	if ae.Message != "" {
		detail += " (" + ae.Message + ")"
	}
	// 408 (request timeout) and 429 are not verdicts: the provider may have
	// committed the operation before answering, so they are AMBIGUOUS and
	// retryable, and a money-moving caller parks on them under MP-10 exactly as
	// on a transport failure.
	if status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
		return &providerAPIError{code: ae.Code, err: &billing.ProtocolError{
			Code:    billing.CodeProviderUnavailable,
			Status:  http.StatusBadGateway,
			Message: "airwallex refused " + op + ": HTTP " + fmt.Sprint(status) + " " + detail,
			Rule:    "B3-provider", Terminal: true,
		}}
	}
	msg := "airwallex is unavailable (" + op + ")"
	if status != 0 {
		msg += ": HTTP " + fmt.Sprint(status) + " " + detail
	}
	if cause != nil {
		msg += ": " + cause.Error()
	}
	return &providerAPIError{code: ae.Code, err: &billing.ProtocolError{
		Code:      billing.CodeProviderUnavailable,
		Status:    http.StatusServiceUnavailable,
		Message:   msg,
		Rule:      "B3-provider",
		Retryable: true,
	}}
}

// apiErrorCode reads the provider's error code off a refusal, for the callers
// that branch on one (a refund of nothing remaining).
func apiErrorCode(err error) string {
	var apiErr *providerAPIError
	if errors.As(err, &apiErr) {
		return apiErr.code
	}
	return ""
}

// parseAirwallexTime accepts the timestamp shapes Airwallex uses.
func parseAirwallexTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, errors.New("empty time")
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05-0700", "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable time %q", s)
}

// minorOf bridges a decimal money field into minor units exactly (MP-9): a
// provider answer that is not minor-aligned is a verification refusal, never
// rounded.
func (g *Gateway) minorOf(field string, n json.Number, currency string) (int64, error) {
	// The currency the PROVIDER names decides the exponent; an object with no
	// currency, or one this adapter has no exponent for, is refused rather than
	// converted at the deployment's scale (MP-9).
	cur := strings.TrimSpace(currency)
	if cur == "" {
		return 0, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "airwallexgw: " + field + " carries no currency, so its exponent is unknown",
			Rule:    "MP-9", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	scale, ok := CurrencyScale(cur)
	if !ok {
		return 0, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "airwallexgw: " + field + " is in currency " + cur + ", whose minor-unit exponent this adapter does not know",
			Rule:    "MP-9", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	return decimalToMinor(field, n, scale)
}

// decimalOf renders minor units as Airwallex's decimal string, without float64.
//
// Fail-closed like its inbound sibling minorOf: no currency means no exponent,
// and a guessed exponent is a wrong amount by a power of ten.
func (g *Gateway) decimalOf(minor int64, currency string) (string, error) {
	cur := strings.TrimSpace(currency)
	if cur == "" {
		return "", &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "airwallexgw: an amount carries no currency, so its exponent is unknown",
			Rule:    "MP-9", Terminal: true,
		}
	}
	scale, ok := CurrencyScale(cur)
	if !ok {
		return "", &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "airwallexgw: currency " + cur + " has no ISO 4217 exponent in the adapter's table",
			Rule:    "MP-9", Terminal: true,
		}
	}
	return minorToDecimal(minor, scale), nil
}

// verificationRefused is the MP-9 refusal for a provider figure the bridge
// cannot represent exactly.
func verificationRefused(field, detail string) error {
	return &billing.ProtocolError{
		Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
		Message: "airwallex reported " + field + " that is not minor-aligned: " + detail,
		Rule:    "MP-9", Terminal: true,
	}
}

var _ = money.Parse

// ActivatedAt is when this adapter booted. The dispute discovery pass uses it as
// the first watermark (plan §5.7: "first run starts from the provider's
// activation timestamp"); disputes on payments taken before the adapter existed
// cannot belong to this deployment.
func (g *Gateway) ActivatedAt() time.Time { return g.activatedAt }

// refuseRedirect is the HTTP client's redirect policy: none. See New.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return errors.New("airwallexgw: refusing to follow a redirect from the provider API to " + req.URL.Redacted())
}
