package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingoutbox"
)

// lifecyclePath is billing's org-lifecycle ingest endpoint (A0 BS-16, delivered
// by B2b).
const lifecyclePath = "/internal/v1/subjects/lifecycle"

// LifecycleSender delivers org lifecycle facts to billing over HTTP.
//
// It is a thin adaptation of the auth-sync sender shape: one POST per event, 2xx
// means delivered, anything else leaves the event in the outbox for the backoff.
type LifecycleSender struct {
	cfg  ClientConfig
	http *http.Client
	log  zerolog.Logger
}

var _ billingoutbox.Sender = (*LifecycleSender)(nil)

// NewLifecycleSender builds the sender.
//
// Its timeout is longer than the authorization client's because it is NOT on the
// request path: a lifecycle event has no user waiting on it, so patience is free
// here and a short timeout would just manufacture retries.
func NewLifecycleSender(cfg ClientConfig, log zerolog.Logger) *LifecycleSender {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.ServiceToken = strings.TrimSpace(cfg.ServiceToken)
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &LifecycleSender{
		cfg:  cfg,
		http: &http.Client{Timeout: timeout, Transport: billingTransport},
		log:  log.With().Str("component", "billing-lifecycle-sender").Logger(),
	}
}

// lifecycleBody is the wire shape. The three identity fields are lifted out of
// the payload so billing can dedupe on (kind, billing_subject_id, event_id)
// without parsing it (BS-16), and subject_version is lifted so it can apply
// BS-16a's ordering rule the same way.
type lifecycleBody struct {
	EventID          string          `json:"event_id"`
	Kind             string          `json:"kind"`
	BillingSubjectID string          `json:"billing_subject_id"`
	SubjectVersion   uint64          `json:"subject_version"`
	OccurredAt       string          `json:"occurred_at"`
	Payload          json.RawMessage `json:"payload"`
}

// Send delivers one event.
func (s *LifecycleSender) Send(ctx context.Context, e billingoutbox.Event) error {
	if s == nil || s.cfg.BaseURL == "" || s.cfg.ServiceToken == "" {
		return fmt.Errorf("billing lifecycle sender is not configured " +
			"(TOKAMAK_BILLING_URL / TOKAMAK_BILLING_SERVICE_TOKEN)")
	}

	payload := e.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	raw, err := json.Marshal(lifecycleBody{
		EventID:          e.EventID.String(),
		Kind:             string(e.Kind),
		BillingSubjectID: e.BillingSubjectID,
		SubjectVersion:   e.SubjectVersion,
		OccurredAt:       e.CreatedAt.UTC().Format(time.RFC3339Nano),
		Payload:          payload,
	})
	if err != nil {
		return fmt.Errorf("marshal lifecycle event: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.BaseURL+lifecyclePath, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("build lifecycle request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.cfg.ServiceToken)

	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("lifecycle delivery failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// Every non-2xx is retried, including 4xx. That is deliberate and it differs
	// from the auth-sync sender, which records permanent rejections: BS-17 makes
	// these FACTS rather than commands, so billing has no lawful reason to refuse
	// one permanently. A 4xx here means a version conflict billing will resolve on
	// re-read (BS-16a), a subject it has not provisioned yet, or a bug — and in
	// all three cases the honest state is "not yet delivered", because giving up
	// leaves the subject permanently in the wrong state with nothing to show it.
	return fmt.Errorf("lifecycle delivery returned %d: %s",
		resp.StatusCode, strings.TrimSpace(string(body)))
}
