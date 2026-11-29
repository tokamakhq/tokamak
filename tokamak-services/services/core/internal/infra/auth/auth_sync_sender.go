package auth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/authsync"
)

// SyncSender delivers outbox events to the auth service's internal
// membership-sync API using the shared core service token. It is the only
// transport between core business flows and auth's RBAC store.
type SyncSender struct {
	authServiceURL   string
	authServiceToken string
	httpClient       *http.Client
}

var _ authsync.Sender = (*SyncSender)(nil)

func NewSyncSender(cfg *config.Config) *SyncSender {
	authURL, authToken := "", ""
	if cfg != nil {
		authURL = cfg.AuthServiceURL
		authToken = cfg.AuthServiceToken
	}
	return &SyncSender{
		authServiceURL:   strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken: strings.TrimSpace(authToken),
		httpClient:       &http.Client{Timeout: 15 * time.Second},
	}
}

func (s *SyncSender) configured() bool {
	return s.authServiceURL != "" && s.authServiceToken != ""
}

// Send routes one event to its auth endpoint. Auth 4xx responses mean the
// event itself is unacceptable (validation, owner-floor conflict) — they
// wrap authsync.ErrPermanent so the dispatcher records and skips instead of
// retrying forever. Everything else (network, 5xx) is transient.
func (s *SyncSender) Send(ctx context.Context, event authsync.Event) error {
	if !s.configured() {
		// Treat as transient: the operator can wire AUTH_SERVICE_URL/TOKEN
		// and the queue drains without losing events.
		return fmt.Errorf("authsync sender not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	method, path, err := s.route(event)
	if err != nil {
		return fmt.Errorf("%w: %w", authsync.ErrPermanent, err)
	}
	// Lifecycle kinds carry the BS-11a monotone subject_version, stamped from
	// the outbox row id here rather than at enqueue (the id does not exist
	// yet then). A malformed stored payload can never become well-formed, so
	// it is permanent.
	body, err := authsync.StampSubjectVersion(event)
	if err != nil {
		return fmt.Errorf("%w: %w", authsync.ErrPermanent, err)
	}
	return s.do(ctx, method, s.authServiceURL+path, body)
}

// OrgLifecyclePath is the auth endpoint that receives every org lifecycle
// fact. One endpoint for all four kinds, with the kind in the path's last
// segment, because auth applies them through one receiver whose switch is
// proved total — see services/auth/internal/http/org_lifecycle_handlers.go.
const OrgLifecyclePath = "/api/auth/internal/organizations/lifecycle/"

// route maps an event kind to its auth internal endpoint. Payload field
// names are the wire contract defined in the authsync domain package.
func (s *SyncSender) route(event authsync.Event) (method, path string, err error) {
	switch event.Kind {
	case authsync.KindOrgUpsert:
		return http.MethodPost, "/api/auth/internal/organizations", nil
	case authsync.KindOrgMemberUpsert:
		var p authsync.OrgMemberUpsertPayload
		if err := authsync.DecodePayload(event, &p); err != nil {
			return "", "", err
		}
		return http.MethodPost, fmt.Sprintf("/api/auth/internal/organizations/%d/members", p.OrgID), nil
	case authsync.KindOrgMemberRemove:
		var p authsync.OrgMemberRemovePayload
		if err := authsync.DecodePayload(event, &p); err != nil {
			return "", "", err
		}
		return http.MethodDelete, fmt.Sprintf("/api/auth/internal/organizations/%d/members/%d", p.OrgID, p.UserID), nil
	case authsync.KindTeamOwnerUpsert:
		var p authsync.TeamOwnerUpsertPayload
		if err := authsync.DecodePayload(event, &p); err != nil {
			return "", "", err
		}
		return http.MethodPost, fmt.Sprintf("/api/auth/internal/teams/%d/owner", p.TeamID), nil
	case authsync.KindTeamMemberUpsert:
		var p authsync.TeamMemberUpsertPayload
		if err := authsync.DecodePayload(event, &p); err != nil {
			return "", "", err
		}
		return http.MethodPost, fmt.Sprintf("/api/auth/internal/teams/%d/members", p.TeamID), nil
	case authsync.KindTeamMemberRemove:
		var p authsync.TeamMemberRemovePayload
		if err := authsync.DecodePayload(event, &p); err != nil {
			return "", "", err
		}
		return http.MethodDelete, fmt.Sprintf("/api/auth/internal/teams/%d/members/%d", p.TeamID, p.UserID), nil
	case authsync.KindScopePurge:
		return http.MethodPost, "/api/auth/internal/scopes/purge", nil
	case authsync.KindOrgArchived, authsync.KindOrgUnarchived,
		authsync.KindOrgDeleted, authsync.KindOrgMerged:
		// The kind travels in the path so auth's receiver never has to trust
		// a `kind` field inside a body it also has to validate; the body then
		// carries only facts about the subject.
		return http.MethodPost, OrgLifecyclePath + string(event.Kind), nil
	default:
		return "", "", fmt.Errorf("unknown auth sync event kind %q", event.Kind)
	}
}

func (s *SyncSender) do(ctx context.Context, method, endpoint string, body []byte) error {
	var reader io.Reader
	if method != http.MethodDelete {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("%w: build request: %w", authsync.ErrPermanent, err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+s.authServiceToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("auth sync request failed: %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// Misconfigured/rotated service token — fixable by the operator, so
		// keep retrying rather than dropping membership facts.
		return fmt.Errorf("auth sync unauthorized (%d): check AUTH_SERVICE_TOKEN", resp.StatusCode)
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%w: auth returned %d: %s", authsync.ErrPermanent, resp.StatusCode, strings.TrimSpace(string(b)))
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("auth sync returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
}
