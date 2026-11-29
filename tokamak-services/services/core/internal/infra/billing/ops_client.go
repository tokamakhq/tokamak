package billing

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OpsClient reaches billing's operator surface, /internal/v1/ops/*, on behalf
// of a platform administrator using core's admin console.
//
// It is a RELAY, not a client with a model of the surface: it carries the
// method, path, query and body up, and the status and JSON body back, so the
// admin console reads exactly what an operator with the ops token would read
// with curl. Billing owns the shape; teaching core the shape would mean two
// places to change on every ops addition.
//
// It holds its OWN credential. Billing insists on one secret per caller
// (services/billing/internal/http/servicetoken.go) so a leaked token names the
// path it leaked from; the admission token core already holds is not reused.
// The ops token grants refunds, activation changes and freeze overrides, and
// this client is the only thing in core that carries it.
type OpsClient struct {
	baseURL string
	token   string
	http    *http.Client
}

// OpsClientConfig is what NewOpsClient needs. An empty Token leaves the client
// unconfigured: Configured() is false and every call answers
// ErrOpsNotConfigured, which the handler turns into a 503 an operator can read.
type OpsClientConfig struct {
	BaseURL string
	Token   string
	Timeout time.Duration
}

// defaultOpsTimeout is longer than the admission client's 3s: an operator
// waiting on a report is not on the inference hot path, and a report over a
// large ledger can take a moment.
const defaultOpsTimeout = 15 * time.Second

// maxOpsResponse bounds what is read back. A report is kilobytes; a listing of
// five hundred wallets is well under a megabyte.
const maxOpsResponse = 4 << 20

// ErrOpsNotConfigured is returned when TOKAMAK_BILLING_OPS_TOKEN (or the
// billing URL) is unset.
var ErrOpsNotConfigured = fmt.Errorf("billing operator surface not configured")

// ErrOpsUnreachable wraps a transport failure to billing.
var ErrOpsUnreachable = fmt.Errorf("billing operator surface unreachable")

func NewOpsClient(cfg OpsClientConfig) *OpsClient {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOpsTimeout
	}
	return &OpsClient{
		baseURL: strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		token:   strings.TrimSpace(cfg.Token),
		http:    &http.Client{Timeout: timeout, Transport: billingTransport},
	}
}

// Configured reports whether both the URL and the ops token are present.
func (c *OpsClient) Configured() bool {
	return c != nil && c.baseURL != "" && c.token != ""
}

// OpsResponse is what came back: the status and the body as billing sent them.
type OpsResponse struct {
	Status      int
	ContentType string
	Body        []byte
}

// Do relays one request. path is relative to /internal/v1/ops (e.g. "/report",
// "/deposits/abc/refund"); query is forwarded as given; body may be nil.
func (c *OpsClient) Do(ctx context.Context, method, path string, query url.Values, body []byte) (OpsResponse, error) {
	if !c.Configured() {
		return OpsResponse{}, ErrOpsNotConfigured
	}
	target := c.baseURL + "/internal/v1/ops" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return OpsResponse{}, fmt.Errorf("billing ops: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return OpsResponse{}, fmt.Errorf("%w: %v", ErrOpsUnreachable, err) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxOpsResponse))
	if err != nil {
		return OpsResponse{}, fmt.Errorf("%w: read response: %v", ErrOpsUnreachable, err) //nolint:errorlint // transport/context errors stay out of the billing error chain so callers classify only by the sentinel
	}
	return OpsResponse{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: payload}, nil
}
