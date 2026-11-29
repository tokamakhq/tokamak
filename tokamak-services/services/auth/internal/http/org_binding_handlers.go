package httpapi

// Internal (core → auth) endpoints for the A2b org-binding contract:
//
//	POST /api/auth/internal/organizations/{id}/revoke-keys
//	     Terminally revoke every live API key bound to the org. Core's
//	     org-deletion flow MUST call this BEFORE deleting the org row.
//
//	GET  /api/auth/internal/org-provisioning-intents?state=REQUESTED&limit=N
//	     The intents core needs to act on.
//
//	POST /api/auth/internal/org-provisioning-intents/{id}/transition
//	     Advance one intent as each provisioning fact becomes durable.
//
// See docs/architecture/billing-subject-contract.md §2 and the "core-side
// handshake" section for the full protocol, including the ordering
// requirement that makes the fail-closed FK safe.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/billingcontract"
)

// orgBindingAudience is the same service-token audience the sibling org-sync
// routes use: these are core→auth calls on the same trust boundary.
const orgBindingAudience = "tokamak-auth"

// handleOrgKeyRevocationRoutes serves the org-deletion hook. It is a separate
// dispatcher from handleOrgSyncRoutes rather than another branch inside it
// because that function's DELETE branch parses `/{id}/members/{userId}` and
// declines anything else — folding a third shape into it would make its two
// path parsers interleave.
//
// It MUST be registered BEFORE handleOrgSyncRoutes: both match the
// `/internal/organizations` prefix, and handleOrgSyncRoutes' POST branch
// would otherwise claim `/{id}/revoke-keys` and answer it as an org upsert
// with a malformed body.
func handleOrgKeyRevocationRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	rest, ok := trimInternalPrefix(c.Request.URL.Path, "/internal/organizations")
	if !ok {
		return false
	}
	orgStr, action, shaped := splitOrgAction(rest)
	if !shaped || action != orgActionRevokeKeys {
		return false
	}
	if c.Request.Method != http.MethodPost {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, orgBindingAudience); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}
	orgID, err := strconv.ParseInt(strings.TrimSpace(orgStr), 10, 64)
	if err != nil || orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid organization id"})
		return true
	}
	revoked, err := store.RevokeAPIKeysForOrganization(c.Request.Context(), orgID)
	if err != nil {
		log.Error().Err(err).Int64("organization_id", orgID).Msg("revoke api keys for organization failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to revoke organization api keys"})
		return true
	}
	remaining, err := store.CountLiveAPIKeysForOrganization(c.Request.Context(), orgID)
	if err != nil {
		log.Error().Err(err).Int64("organization_id", orgID).Msg("count live api keys for organization failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify organization api keys"})
		return true
	}
	// `remaining_live` is what makes this endpoint usable as a gate rather than
	// fire-and-forget: a caller retries until it reads 0. A key minted between
	// the UPDATE and the COUNT shows up here, so reporting the count turns a
	// confusing failure into a retry the caller understands.
	//
	// Read it precisely: it counts LIVE (non-revoked) credentials, which is what
	// "this org can no longer spend" means. It is NOT a hard-delete readiness
	// check. Revocation deliberately does not clear organization_id — the
	// binding is immutable (PB-2) and must survive for attribution — so a
	// revoked key still REFERENCES the org row and `ON DELETE RESTRICT` still
	// refuses a physical `DELETE FROM organizations`. That is by design: auth's
	// org mirror is tombstoned in place (`deleted_at`), never hard-deleted, per
	// BS-7. An operator who genuinely must remove the row has to clear the
	// referencing keys by hand and accepts losing the ability to attribute their
	// historical spend. See docs/architecture/billing-subject-contract.md §2.3.
	c.JSON(http.StatusOK, gin.H{
		"organization_id": orgID,
		"revoked":         revoked,
		"remaining_live":  remaining,
	})
	return true
}

const orgActionRevokeKeys = "revoke-keys"

// splitOrgAction parses "/{id}/{action}" into its parts. The bool is the SHAPE
// verdict, kept separate from the values so this dispatcher can decline a path
// that belongs to a sibling (e.g. "/{id}/members") instead of reporting a bad
// id on a route it does not own.
func splitOrgAction(rest string) (orgID, action string, ok bool) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(rest), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// trimInternalPrefix strips whichever of the two mount prefixes the request
// used. Both are live (the gateway forwards /api/auth/... while in-cluster
// callers may use /auth/...), and every internal dispatcher has to handle
// both — so it is one helper rather than a repeated switch.
func trimInternalPrefix(path, suffix string) (string, bool) {
	for _, base := range []string{"/api/auth", "/auth"} {
		prefix := base + suffix
		if strings.HasPrefix(path, prefix) {
			return strings.TrimPrefix(path, prefix), true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Provisioning intents
// ---------------------------------------------------------------------------

type provisioningIntentResponse struct {
	ID          string `json:"id"`
	OwnerUserID int64  `json:"owner_user_id"`
	State       string `json:"state"`
	// FailureReason is one of the closed set in contract PP-5. Present
	// exactly when the state is FAILED / BLOCKED / ABANDONED.
	FailureReason string `json:"failure_reason,omitempty"`
	// OrganizationID / BillingSubjectID are set from PROVISIONED_CORE onward.
	OrganizationID   int64  `json:"organization_id,omitempty"`
	BillingSubjectID string `json:"billing_subject_id,omitempty"`
	DeadlineAt       string `json:"deadline_at"`
	// StateVersion is the value a caller echoes back as expected_version to
	// make its transition conditional. Advancing on every transition is what
	// turns a redelivered command into a detected duplicate rather than a
	// second application.
	StateVersion int64  `json:"state_version"`
	ActivatedAt  string `json:"activated_at,omitempty"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
	// UsableForInference mirrors contract PP-2 so a caller never has to
	// re-derive the admission rule from the state name.
	UsableForInference bool `json:"usable_for_inference"`
}

func provisioningIntentResponseFrom(intent orgprovisioning.Intent) provisioningIntentResponse {
	out := provisioningIntentResponse{
		ID:                 intent.ID,
		OwnerUserID:        intent.OwnerUserID,
		State:              string(intent.State),
		FailureReason:      string(intent.FailureReason),
		OrganizationID:     intent.OrganizationID,
		BillingSubjectID:   intent.BillingSubjectID,
		DeadlineAt:         intent.DeadlineAt.UTC().Format(timeFormatRFC3339),
		StateVersion:       intent.StateVersion,
		CreatedAt:          intent.CreatedAt.UTC().Format(timeFormatRFC3339),
		UpdatedAt:          intent.UpdatedAt.UTC().Format(timeFormatRFC3339),
		UsableForInference: billingcontract.ProvisioningUsableForInference(intent.State),
	}
	if intent.ActivatedAt != nil {
		out.ActivatedAt = intent.ActivatedAt.UTC().Format(timeFormatRFC3339)
	}
	return out
}

const timeFormatRFC3339 = "2006-01-02T15:04:05Z07:00"

type transitionIntentRequest struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// ExpectedVersion makes the write conditional. Optional, but core SHOULD
	// send the version it read: without it two concurrent drivers can both
	// apply a transition and the second one's effect silently wins.
	ExpectedVersion  int64  `json:"expected_version,omitempty"`
	OrganizationID   int64  `json:"organization_id,omitempty"`
	BillingSubjectID string `json:"billing_subject_id,omitempty"`
}

// ensureIntentRequest is the body of POST "" — core's web-bootstrap entry
// point (D1) asking for the user's personal-org intent.
type ensureIntentRequest struct {
	OwnerUserID int64 `json:"owner_user_id"`
}

// handleProvisioningIntentRoutes serves the four intent endpoints core drives.
//
// Recognized shapes, and anything else DECLINES so the dispatcher falls
// through to its 404 rather than reporting a bad id on a route that does not
// exist (the same discipline splitAPIKeyAction documents):
//
//	GET  ""                    -> list by state
//	POST ""                    -> ensure the intent for one zero-org user (D1)
//	GET  "<id>"                -> read one
//	POST "<id>/transition"     -> advance one
func handleProvisioningIntentRoutes(c *gin.Context, svc *application.OrgProvisioningService, serviceTokenSvc *application.ServiceTokenService) bool {
	rest, ok := trimInternalPrefix(c.Request.URL.Path, "/internal/org-provisioning-intents")
	if !ok {
		return false
	}
	rest = strings.Trim(strings.TrimSpace(rest), "/")
	isList := rest == "" && c.Request.Method == http.MethodGet
	isEnsure := rest == "" && c.Request.Method == http.MethodPost
	intentID, action, shaped := splitOrgAction(rest)
	isTransition := shaped && action == "transition" && c.Request.Method == http.MethodPost
	// The no-slash requirement is what keeps a deeper unknown path (".../a/b/c")
	// from being read as a single-intent GET whose id happens to contain
	// slashes. Without it that path answered 404 intent_not_found — a
	// plausible-looking lie about an id nobody sent.
	isGet := rest != "" && !strings.Contains(rest, "/") && c.Request.Method == http.MethodGet
	if !isList && !isEnsure && !isTransition && !isGet {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, orgBindingAudience); !ok {
		return true
	}
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "org provisioning unavailable"})
		return true
	}
	switch {
	case isList:
		handleListProvisioningIntents(c, svc)
	case isEnsure:
		handleEnsureProvisioningIntent(c, svc)
	case isGet:
		handleGetProvisioningIntent(c, svc, rest)
	default:
		handleTransitionProvisioningIntent(c, svc, intentID)
	}
	return true
}

func handleEnsureProvisioningIntent(c *gin.Context, svc *application.OrgProvisioningService) {
	var req ensureIntentRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.OwnerUserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "owner_user_id is required"})
		return
	}
	intent, err := svc.EnsureIntentForUser(c.Request.Context(), req.OwnerUserID)
	switch {
	case err == nil:
		memberships, readErr := svc.OnboardingMemberships(c.Request.Context(), req.OwnerUserID)
		if readErr != nil {
			writeProvisioningError(c, readErr)
			return
		}
		c.JSON(http.StatusOK, struct {
			provisioningIntentResponse
			Memberships []identity.OrganizationMembership `json:"memberships"`
		}{provisioningIntentResponseFrom(intent), memberships})
	case errors.Is(err, application.ErrOnboardingIneligible):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "onboarding_ineligible"})
	case errors.Is(err, application.ErrUserHasOrganizations):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "user_has_organizations"})
	case errors.Is(err, application.ErrOrgProvisioningNotWired):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error(), "code": "provisioning_disabled"})
	default:
		writeProvisioningError(c, err)
	}
}

func handleListProvisioningIntents(c *gin.Context, svc *application.OrgProvisioningService) {
	state := billingcontract.ProvisioningState(strings.ToUpper(strings.TrimSpace(c.Query("state"))))
	if state == billingcontract.ProvisioningUnset {
		state = billingcontract.ProvisioningRequested
	}
	if !billingcontract.ValidProvisioningState(state) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown provisioning state"})
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(c.Query("limit")))
	intents, err := svc.List(c.Request.Context(), state, limit)
	if err != nil {
		writeProvisioningError(c, err)
		return
	}
	items := make([]provisioningIntentResponse, 0, len(intents))
	for _, intent := range intents {
		items = append(items, provisioningIntentResponseFrom(intent))
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func handleGetProvisioningIntent(c *gin.Context, svc *application.OrgProvisioningService, id string) {
	intent, err := svc.Get(c.Request.Context(), id)
	if err != nil {
		writeProvisioningError(c, err)
		return
	}
	c.JSON(http.StatusOK, provisioningIntentResponseFrom(intent))
}

func handleTransitionProvisioningIntent(c *gin.Context, svc *application.OrgProvisioningService, id string) {
	var req transitionIntentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	state := billingcontract.ProvisioningState(strings.ToUpper(strings.TrimSpace(req.State)))
	if !billingcontract.ValidProvisioningState(state) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown provisioning state"})
		return
	}
	// The reason is lower-cased, unlike the state: the contract spells states
	// in SCREAMING_CASE and reasons in snake_case, and normalizing each to its
	// own convention means a caller's casing can never be the difference
	// between an accepted and a rejected transition.
	reason := billingcontract.ProvisioningFailureReason(strings.ToLower(strings.TrimSpace(req.Reason)))
	intent, err := svc.Transition(c.Request.Context(), id, orgprovisioning.Transition{
		ExpectedVersion:  req.ExpectedVersion,
		State:            state,
		Reason:           reason,
		OrganizationID:   req.OrganizationID,
		BillingSubjectID: strings.TrimSpace(req.BillingSubjectID),
	})
	if err != nil {
		writeProvisioningError(c, err)
		return
	}
	c.JSON(http.StatusOK, provisioningIntentResponseFrom(intent))
}

// writeProvisioningError maps the provisioning errors onto status codes with
// stable machine-readable codes, because core's driver has to branch on them:
// a 409 means "re-read and decide again", a 422 means "this command is
// permanently wrong, stop retrying", and a 500 means "retry later".
func writeProvisioningError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, orgprovisioning.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": orgprovisioning.ErrNotFound.Error(), "code": "intent_not_found"})
	case errors.Is(err, orgprovisioning.ErrVersionConflict):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "intent_version_conflict"})
	case errors.Is(err, orgprovisioning.ErrReadBackIncomplete):
		// Retryable: the outbox has most likely not finished writing the
		// mirror, the membership and the owner grant. 409 so core re-reads and
		// tries again rather than treating it as a permanent rejection.
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "provisioning_readback_incomplete"})
	case errors.Is(err, orgprovisioning.ErrKeyBindingInconsistent):
		// Not retryable and not self-healing: a key reached this intent's key
		// set carrying the wrong payer. Log loudly — this is a data-integrity
		// alert, not a client error.
		log.Error().Err(err).Str("path", c.Request.URL.Path).
			Msg("activation aborted: intent keys carry an unexpected billing subject")
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "key_binding_inconsistent"})
	case errors.Is(err, orgprovisioning.ErrReasonMismatch):
		// A redelivery naming a different failure reason is a different fact,
		// not a duplicate. 409 so the caller re-reads and decides.
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "intent_reason_conflict"})
	case errors.Is(err, orgprovisioning.ErrSubjectMalformed):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "subject_malformed"})
	case errors.Is(err, orgprovisioning.ErrSubjectMismatch):
		// PP-3 calls this a hard stop and a P1: two views disagree about which
		// org this key will bill, which is the corruption BS-3 exists to
		// prevent. Log at error level so it pages rather than being read out
		// of a 4xx counter.
		log.Error().Err(err).Str("path", c.Request.URL.Path).
			Msg("org provisioning subject divergence; investigate before retrying")
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "subject_divergence"})
	case errors.Is(err, billingcontract.ErrProvisioningNotPermitted),
		errors.Is(err, billingcontract.ErrProvisioningUnknownState),
		errors.Is(err, billingcontract.ErrProvisioningReasonRequired),
		errors.Is(err, billingcontract.ErrProvisioningReasonInvalid),
		errors.Is(err, orgprovisioning.ErrSubjectRequired):
		// 422, not 400: the request is syntactically fine and the caller is
		// authorized — it is the transition that the state machine forbids.
		// Core's dispatcher treats 4xx-other-than-401/403 as a PERMANENT
		// failure and stops retrying, which is the right response to a
		// command that can never become legal.
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "transition_not_permitted"})
	case errors.Is(err, application.ErrProvisioningUnavailable):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		log.Error().Err(err).Str("path", c.Request.URL.Path).Msg("org provisioning request failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to process provisioning intent"})
	}
}
