package auth

// HTTP client for auth's internal personal-org provisioning-intent API
// (docs/architecture/billing-subject-contract.md §2.3):
//
//	GET  /api/auth/internal/org-provisioning-intents?state=<STATE>&limit=<n>
//	POST /api/auth/internal/org-provisioning-intents                 (D1: ensure for a user)
//	POST /api/auth/internal/org-provisioning-intents/{intentId}/transition
//
// All are gated by the core SERVICE TOKEN (audience tokamak-auth), the same
// credential the org-sync routes already use — so this shares
// TOKAMAK_AUTH_SERVICE_TOKEN with SyncSender rather than introducing another.
//
// The driver this feeds, and the web-bootstrap path that asks for intents, are
// both gated behind ORG_PROVISIONING_ENABLED (default false) so the two halves
// are switched on together.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/orgprovisioning"
)

const (
	provisioningIntentsPath = "/api/auth/internal/org-provisioning-intents"

	// Stable machine-readable codes auth returns alongside its 4xx bodies.
	// Branching on the CODE rather than on the status is required because two
	// different 422s mean different things: one is a driver bug, the other is
	// a P1 data-corruption stop.
	codeIntentNotFound        = "intent_not_found"
	codeIntentVersionConflict = "intent_version_conflict"
	codeIntentReasonConflict  = "intent_reason_conflict"
	codeTransitionNotAllowed  = "transition_not_permitted"
	codeSubjectDivergence     = "subject_divergence"
	codeSubjectMalformed      = "subject_malformed"
	codeUserHasOrganizations  = "user_has_organizations"
	codeProvisioningDisabled  = "provisioning_disabled"
)

// OrgProvisioningClient implements orgprovisioning.IntentClient.
type OrgProvisioningClient struct {
	authServiceURL   string
	authServiceToken string
	httpClient       *http.Client
}

var (
	_ orgprovisioning.IntentClient    = (*OrgProvisioningClient)(nil)
	_ orgprovisioning.IntentRequester = (*OrgProvisioningClient)(nil)
)

func NewOrgProvisioningClient(cfg *config.Config) *OrgProvisioningClient {
	authURL, authToken := "", ""
	if cfg != nil {
		authURL = cfg.AuthServiceURL
		authToken = cfg.AuthServiceToken
	}
	return &OrgProvisioningClient{
		authServiceURL:   strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken: strings.TrimSpace(authToken),
		httpClient:       &http.Client{Timeout: 15 * time.Second},
	}
}

// Configured reports whether the client can reach auth at all.
func (c *OrgProvisioningClient) Configured() bool {
	return c != nil && c.authServiceURL != "" && c.authServiceToken != ""
}

// intentDTO is auth's wire shape for one intent.
type intentDTO struct {
	Memberships      []orgprovisioning.OnboardingMembership `json:"memberships"`
	ID               string                                 `json:"id"`
	OwnerUserID      int64                                  `json:"owner_user_id"`
	State            string                                 `json:"state"`
	FailureReason    string                                 `json:"failure_reason"`
	OrganizationID   int64                                  `json:"organization_id"`
	BillingSubjectID string                                 `json:"billing_subject_id"`
	DeadlineAt       string                                 `json:"deadline_at"`
	StateVersion     int64                                  `json:"state_version"`
}

func (d intentDTO) toDomain() orgprovisioning.Intent {
	intent := orgprovisioning.Intent{
		Memberships:      d.Memberships,
		ID:               d.ID,
		State:            orgprovisioning.State(strings.ToUpper(strings.TrimSpace(d.State))),
		Reason:           orgprovisioning.Reason(strings.ToLower(strings.TrimSpace(d.FailureReason))),
		BillingSubjectID: strings.TrimSpace(d.BillingSubjectID),
		StateVersion:     d.StateVersion,
	}
	// Negative ids cannot exist and would wrap on conversion to uint, so they
	// are dropped rather than converted into a plausible-looking large id.
	if d.OwnerUserID > 0 {
		intent.OwnerUserID = uint(d.OwnerUserID)
	}
	if d.OrganizationID > 0 {
		intent.OrganizationID = uint(d.OrganizationID)
	}
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(d.DeadlineAt)); err == nil {
		intent.DeadlineAt = parsed.UTC()
	}
	return intent
}

type intentListResponse struct {
	Items []intentDTO `json:"items"`
}

// List fetches intents in one state. Auth orders them by deadline ascending.
func (c *OrgProvisioningClient) List(ctx context.Context, state orgprovisioning.State, limit int) ([]orgprovisioning.Intent, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("org provisioning client not configured (AUTH_SERVICE_URL / TOKAMAK_AUTH_SERVICE_TOKEN)")
	}
	if limit <= 0 {
		limit = 25
	}
	query := url.Values{}
	query.Set("state", string(state))
	query.Set("limit", strconv.Itoa(limit))
	endpoint := c.authServiceURL + provisioningIntentsPath + "?" + query.Encode()

	body, err := c.do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var decoded intentListResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode provisioning intent list: %w", err)
	}
	out := make([]orgprovisioning.Intent, 0, len(decoded.Items))
	for _, item := range decoded.Items {
		intent := item.toDomain()
		if intent.ID == "" || !orgprovisioning.ValidState(intent.State) {
			// A row we cannot interpret is skipped rather than acted on: the
			// driver's next step would be derived from a state it does not
			// know, and guessing is how an intent gets advanced wrongly.
			continue
		}
		out = append(out, intent)
	}
	return out, nil
}

type ensureIntentRequestDTO struct {
	OwnerUserID int64 `json:"owner_user_id"`
}

// EnsureIntentForUser asks auth for the user's personal-org intent, creating
// a REQUESTED one when none exists (D1, the web-bootstrap entry point). Auth
// converges on the PP-4 anchor, so calling this twice returns one intent.
//
// Two auth refusals are mapped onto sentinels the bootstrap service branches
// on; they are read from the (status, code) pair BEFORE the generic
// classifier, because that classifier treats every 5xx as transient and a
// 503 provisioning_disabled is a configuration fact, not a blip.
func (c *OrgProvisioningClient) EnsureIntentForUser(ctx context.Context, userID uint) (orgprovisioning.Intent, error) {
	if !c.Configured() {
		return orgprovisioning.Intent{}, fmt.Errorf("org provisioning client not configured (AUTH_SERVICE_URL / TOKAMAK_AUTH_SERVICE_TOKEN)")
	}
	if userID == 0 {
		return orgprovisioning.Intent{}, fmt.Errorf("org provisioning: owner user id is required")
	}
	raw, err := json.Marshal(ensureIntentRequestDTO{OwnerUserID: int64(userID)}) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	if err != nil {
		return orgprovisioning.Intent{}, fmt.Errorf("encode ensure-intent request: %w", err)
	}
	status, payload, err := c.doRaw(ctx, http.MethodPost, c.authServiceURL+provisioningIntentsPath, raw)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	if status >= 300 {
		var decoded errorResponse
		_ = json.Unmarshal(payload, &decoded)
		switch {
		case status == http.StatusForbidden && decoded.Code == "onboarding_ineligible":
			return orgprovisioning.Intent{}, orgprovisioning.ErrOnboardingIneligible
		case status == http.StatusConflict && decoded.Code == codeUserHasOrganizations:
			return orgprovisioning.Intent{}, orgprovisioning.ErrUserHasOrganizations
		case status == http.StatusServiceUnavailable && decoded.Code == codeProvisioningDisabled:
			return orgprovisioning.Intent{}, orgprovisioning.ErrProvisioningDisabled
		}
		return orgprovisioning.Intent{}, classifyProvisioningError(status, payload)
	}
	var decoded intentDTO
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return orgprovisioning.Intent{}, fmt.Errorf("decode ensure-intent response: %w", err)
	}
	intent := decoded.toDomain()
	if intent.ID == "" || !orgprovisioning.ValidState(intent.State) {
		return orgprovisioning.Intent{}, fmt.Errorf("auth returned an intent with no id or an unknown state %q", decoded.State)
	}
	return intent, nil
}

type transitionRequestDTO struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// ExpectedVersion carries the CAS guard and is therefore always on the wire,
	// with no `omitempty`.
	//
	// A fresh intent's first transition has StateVersion == 0, and `omitempty`
	// drops a zero int — so exactly the request that opens the race would have
	// travelled with no guard at all, and auth would have had nothing to compare.
	// Every driver call site sets this field unconditionally, so "absent" never
	// meant "no expectation"; it only ever meant "expected version zero", which
	// is a real and checkable value.
	ExpectedVersion  int64  `json:"expected_version"`
	OrganizationID   int64  `json:"organization_id,omitempty"`
	BillingSubjectID string `json:"billing_subject_id,omitempty"`
}

// Transition applies one state change and returns the intent auth reports back.
func (c *OrgProvisioningClient) Transition(ctx context.Context, id string, req orgprovisioning.TransitionRequest) (orgprovisioning.Intent, error) {
	if !c.Configured() {
		return orgprovisioning.Intent{}, fmt.Errorf("org provisioning client not configured (AUTH_SERVICE_URL / TOKAMAK_AUTH_SERVICE_TOKEN)")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return orgprovisioning.Intent{}, orgprovisioning.ErrIntentNotFound
	}
	payload := transitionRequestDTO{
		State:            string(req.State),
		Reason:           string(req.Reason),
		ExpectedVersion:  req.ExpectedVersion,
		BillingSubjectID: req.BillingSubjectID,
	}
	if req.OrganizationID > 0 {
		payload.OrganizationID = int64(req.OrganizationID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return orgprovisioning.Intent{}, fmt.Errorf("encode transition request: %w", err)
	}
	endpoint := c.authServiceURL + provisioningIntentsPath + "/" + url.PathEscape(id) + "/transition"
	body, err := c.do(ctx, http.MethodPost, endpoint, raw)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	var decoded intentDTO
	if err := json.Unmarshal(body, &decoded); err != nil {
		return orgprovisioning.Intent{}, fmt.Errorf("decode transition response: %w", err)
	}
	return decoded.toDomain(), nil
}

// do performs the request and maps auth's response onto the driver's error
// taxonomy. Anything not mapped to a sentinel is transient by definition —
// the driver retries it on the next tick — so the mapping is where "retry
// forever" and "stop now" are decided.
func (c *OrgProvisioningClient) do(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	status, payload, err := c.doRaw(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if status < 300 {
		return payload, nil
	}
	return nil, classifyProvisioningError(status, payload)
}

// doRaw performs the request and returns the status and body unclassified,
// for callers whose (status, code) vocabulary differs from the driver's.
func (c *OrgProvisioningClient) doRaw(ctx context.Context, method, endpoint string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("build provisioning request: %w", err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("provisioning request failed: %w", err)
	}
	defer resp.Body.Close()
	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 300 && readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read provisioning response: %w", readErr)
	}
	return resp.StatusCode, payload, nil
}

type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func classifyProvisioningError(status int, payload []byte) error {
	var decoded errorResponse
	_ = json.Unmarshal(payload, &decoded)
	detail := strings.TrimSpace(decoded.Error)
	if detail == "" {
		detail = strings.TrimSpace(string(payload))
	}

	// TRANSIENT DECISIONS COME FIRST, and they are made on the STATUS ALONE.
	//
	// An earlier version switched on the body `code` before looking at the
	// status, which meant a 503 that happened to carry a stale or proxied
	// `subject_divergence` body was classified as a permanent P1 stop. Every
	// 5xx must retry regardless of what its body says: the body of a
	// server-error response is not a statement about the command.
	switch {
	case status >= 500:
		return fmt.Errorf("provisioning request returned %d: %s", status, detail)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// A rotated or misconfigured service token. Transient on purpose: an
		// operator can fix it and the handshake resumes, whereas treating it
		// as permanent would strand every in-flight intent.
		return fmt.Errorf("provisioning request unauthorized (%d): check TOKAMAK_AUTH_SERVICE_TOKEN", status)
	}

	// Then the documented (status, code) PAIRS. Matching the pair rather than
	// the code alone keeps a body from overriding a status it does not belong
	// to; matching the code rather than the status alone is still required
	// because 409 and 422 each cover two outcomes that need opposite handling
	// (re-read vs stop, driver bug vs P1 corruption).
	switch {
	case status == http.StatusNotFound && decoded.Code == codeIntentNotFound:
		return fmt.Errorf("%w: %s", orgprovisioning.ErrIntentNotFound, detail)
	case status == http.StatusConflict &&
		(decoded.Code == codeIntentVersionConflict || decoded.Code == codeIntentReasonConflict):
		return fmt.Errorf("%w: %s", orgprovisioning.ErrVersionConflict, detail)
	case status == http.StatusUnprocessableEntity && decoded.Code == codeTransitionNotAllowed:
		return fmt.Errorf("%w: %s", orgprovisioning.ErrTransitionNotPermitted, detail)
	case status == http.StatusUnprocessableEntity && decoded.Code == codeSubjectDivergence:
		return fmt.Errorf("%w: %s", orgprovisioning.ErrSubjectDivergence, detail)
	case status == http.StatusUnprocessableEntity && decoded.Code == codeSubjectMalformed:
		// The driver sent a subject that cannot be a billing subject. Not a
		// divergence — nothing disagrees — but equally not retryable, and
		// equally a driver bug.
		return fmt.Errorf("%w: %s", orgprovisioning.ErrTransitionNotPermitted, detail)
	}

	// Finally, 4xx statuses with no code we recognise.
	switch status {
	case http.StatusNotFound:
		// Deliberately NOT mapped to ErrIntentNotFound. An uncoded 404 is at
		// least as likely to be a missing ROUTE — auth not yet deployed with
		// the provisioning endpoints, or a gateway path that does not exist —
		// as a missing intent, and treating a whole undeployed API as "this
		// intent is gone" would silently drop every in-flight handshake.
		// Transient, so it resolves itself once the endpoint exists.
		return fmt.Errorf("provisioning request returned 404 with no error code (is auth deployed with the provisioning endpoints?): %s", detail)
	case http.StatusConflict:
		return fmt.Errorf("%w: auth returned 409 with no error code: %s", orgprovisioning.ErrVersionConflict, detail)
	case http.StatusUnprocessableEntity, http.StatusBadRequest:
		// Permanent rather than retried: auth is telling us the command is
		// wrong, and hammering it would neither fix the command nor surface
		// the problem.
		return fmt.Errorf("%w: auth returned %d: %s", orgprovisioning.ErrTransitionNotPermitted, status, detail)
	default:
		return fmt.Errorf("provisioning request returned %d: %s", status, detail)
	}
}
