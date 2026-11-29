package httpapi

// The internal core→auth receiver for explicit org lifecycle facts
// (billing subject contract BS-16/BS-18, open question Q5):
//
//	POST /api/auth/internal/organizations/lifecycle/{kind}
//
// where {kind} is one of org.archived, org.unarchived, org.deleted,
// org.merged. One endpoint with the kind in the path, rather than four
// endpoints or a `kind` field in the body: the dispatcher then has one shape
// to recognise, and the receiver never has to trust a discriminator inside a
// body it also has to validate.
//
// Why these exist at all when org.upsert already carries archived_at: an
// upsert is a state SNAPSHOT. A consumer that stores money cannot derive a
// transition from a snapshot, cannot derive a deletion from a MISSING
// snapshot, and must not derive one from scope.purge (an RBAC-cleanup
// instruction with no ordering guarantee relative to the org row) — BS-18.

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// orgLifecycleAudience is the same service-token audience the sibling org-sync
// routes use: this is a core→auth call on the same trust boundary.
const orgLifecycleAudience = "tokamak-auth"

// orgLifecyclePathSuffix is the mount, relative to the /api/auth or /auth
// prefix.
const orgLifecyclePathSuffix = "/internal/organizations/lifecycle/"

// Lifecycle kinds, as they appear in the path. They are the wire contract with
// core's authsync.EventKind constants — change them only together.
const (
	kindOrgArchived   = "org.archived"
	kindOrgUnarchived = "org.unarchived"
	kindOrgDeleted    = "org.deleted"
	kindOrgMerged     = "org.merged"
)

// orgLifecycleKinds is the total set this receiver handles. It is the single
// enumeration: applyOrgLifecycleFact's switch is proved total against it by
// TestOrgLifecycleSwitchIsTotal, so a kind added to core without a receiver
// here fails a test instead of being answered 400 in production and dropped.
func orgLifecycleKinds() []string {
	return []string{kindOrgArchived, kindOrgUnarchived, kindOrgDeleted, kindOrgMerged}
}

func isKnownOrgLifecycleKind(kind string) bool {
	for _, known := range orgLifecycleKinds() {
		if known == kind {
			return true
		}
	}
	return false
}

// Validation refusals. Each is a PERMANENT rejection: the fact as sent can
// never become acceptable, so core's dispatcher records it in
// auth_sync_outbox.last_error and stops retrying instead of wedging the queue.
var (
	errUnknownLifecycleKind  = errors.New("unknown org lifecycle kind")
	errMissingOrgID          = errors.New("org_id is required")
	errMissingBillingSubject = errors.New("billing_subject_id is required")
	errMalformedSubject      = errors.New("billing_subject_id must match ^org_[0-9a-f]{16}$")
	errMissingVersion        = errors.New("subject_version must be a positive integer")
	errMalformedOccurredAt   = errors.New("occurred_at must be an RFC3339 timestamp")
	errMissingMergeSurvivor  = errors.New("into_org_id and into_billing_subject_id are required for org.merged")
	errSelfMerge             = errors.New("an organization cannot be merged into itself")
)

// canonicalSubject is BS-1's literal form: `org_` plus exactly 16 lowercase hex
// characters. Anchored at both ends so a longer string cannot pass on a prefix
// match.
var canonicalSubject = regexp.MustCompile(`^org_[0-9a-f]{16}$`)

// orgLifecycleStore is the narrow store surface this receiver needs. Declared
// as an interface (unlike the sibling sync handlers, which take *Store
// directly) so the lifecycle semantics — terminal-state refusal, tombstoning,
// key revocation — are unit-testable without a Postgres.
type orgLifecycleStore interface {
	SetOrganizationMirrorArchived(ctx *gin.Context, orgID int64, billingSubjectID string, archived bool, at time.Time) (authpostgres.OrgLifecycleOutcome, error)
	TerminalizeOrganizationMirror(ctx *gin.Context, orgID int64, billingSubjectID string, at time.Time) (authpostgres.OrgLifecycleOutcome, error)
	RecordOrgLifecycleFact(ctx *gin.Context, fact authpostgres.OrgLifecycleFact, outcome authpostgres.OrgLifecycleOutcome) error
}

// storeOrgLifecycleAdapter binds *authpostgres.Store to orgLifecycleStore.
// It exists only to pass c.Request.Context() through: the store methods take a
// context.Context, and threading the gin context itself into the interface
// keeps the fake in tests from having to fabricate one.
type storeOrgLifecycleAdapter struct{ store *authpostgres.Store }

func (a storeOrgLifecycleAdapter) SetOrganizationMirrorArchived(c *gin.Context, orgID int64, billingSubjectID string, archived bool, at time.Time) (authpostgres.OrgLifecycleOutcome, error) {
	return a.store.SetOrganizationMirrorArchived(c.Request.Context(), orgID, billingSubjectID, archived, at)
}

func (a storeOrgLifecycleAdapter) TerminalizeOrganizationMirror(c *gin.Context, orgID int64, billingSubjectID string, at time.Time) (authpostgres.OrgLifecycleOutcome, error) {
	return a.store.TerminalizeOrganizationMirror(c.Request.Context(), orgID, billingSubjectID, at)
}

func (a storeOrgLifecycleAdapter) RecordOrgLifecycleFact(c *gin.Context, fact authpostgres.OrgLifecycleFact, outcome authpostgres.OrgLifecycleOutcome) error {
	return a.store.RecordOrgLifecycleFact(c.Request.Context(), fact, outcome)
}

// handleOrgLifecycleRoutes serves the lifecycle receiver.
//
// It MUST be registered BEFORE handleOrgSyncRoutes. Both match the
// `/internal/organizations` prefix; org-sync's POST branch claims `rest == ""`
// and `rest` ending in `/members` and declines everything else today, so the
// ordering is currently belt-and-braces — but a future branch there would
// otherwise claim `/lifecycle/...` and answer it as a malformed org upsert.
func handleOrgLifecycleRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	kind, ok := orgLifecycleKindFromPath(c.Request.URL.Path)
	if !ok {
		return false
	}
	if c.Request.Method != http.MethodPost {
		// 405, not a fall-through. Declining a path this dispatcher OWNS lets
		// a later hand-written dispatcher — or the core-compat reverse proxy —
		// claim the lifecycle URL and answer it as something else. Claiming it
		// with an explicit refusal keeps the mount unambiguous.
		c.Header("Allow", http.MethodPost)
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "org lifecycle facts are POST-only"})
		return true
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, orgLifecycleAudience); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}
	serveOrgLifecycleFact(c, storeOrgLifecycleAdapter{store: store}, kind)
	return true
}

// orgLifecycleKindFromPath extracts the kind from a lifecycle path, reporting
// false for anything that is not one. An UNKNOWN kind under the lifecycle
// mount still reports true (with the raw segment) so the handler can answer a
// deliberate 400 rather than let the request fall through to the core-compat
// proxy, which would forward a financial fact to a service that has no idea
// what it is.
func orgLifecycleKindFromPath(path string) (string, bool) {
	rest, ok := trimAuthPrefix(path, orgLifecyclePathSuffix)
	if !ok {
		return "", false
	}
	rest = strings.Trim(strings.TrimSpace(rest), "/")
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

// trimAuthPrefix strips whichever of the two live mount prefixes the request
// used. The gateway forwards /api/auth/... while in-cluster callers may use
// /auth/..., and every internal dispatcher has to accept both.
func trimAuthPrefix(path, suffix string) (string, bool) {
	for _, base := range []string{"/api/auth", "/auth"} {
		prefix := base + suffix
		if strings.HasPrefix(path, prefix) {
			return strings.TrimPrefix(path, prefix), true
		}
	}
	return "", false
}

// orgLifecycleRequest is the wire shape core's authsync payloads produce. The
// field names are the contract with core/internal/domain/authsync — change
// them only together.
type orgLifecycleRequest struct {
	OrgID            int64  `json:"org_id"`
	BillingSubjectID string `json:"billing_subject_id"`
	SubjectVersion   int64  `json:"subject_version"`
	OccurredAt       string `json:"occurred_at"`
	Actor            string `json:"actor"`

	// org.merged sends the two sides under their own names. `from` is the
	// absorbed org, `into` is the survivor.
	FromOrgID            int64  `json:"from_org_id"`
	FromBillingSubjectID string `json:"from_billing_subject_id"`
	IntoOrgID            int64  `json:"into_org_id"`
	IntoBillingSubjectID string `json:"into_billing_subject_id"`
}

func serveOrgLifecycleFact(c *gin.Context, store orgLifecycleStore, kind string) {
	var req orgLifecycleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	fact, err := orgLifecycleFactFrom(kind, req)
	if err != nil {
		// 400 makes core's dispatcher record a PERMANENT rejection in
		// auth_sync_outbox.last_error. That is the right answer for a
		// malformed fact — retrying reproduces it — and the row stays in the
		// outbox forever as the durable record that it arrived.
		//
		// The rejection is ALSO recorded on the auth side, best-effort and
		// only when there is enough of a fact to key on. Without this, a
		// malformed financial fact left no trace whatsoever in the store that
		// received it: the only record was in core's outbox, which an auth-side
		// investigation does not read.
		recordOrgLifecycleRejection(c, store, fact, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	outcome, err := applyOrgLifecycleFact(c, store, fact)
	if err != nil {
		log.Error().Err(err).Str("kind", kind).Int64("organization_id", fact.OrgID).
			Msg("org lifecycle fact could not be applied")
		if errors.Is(err, errUnknownLifecycleKind) {
			// Defensive: orgLifecycleFactFrom already refused it. A 500 here
			// would make core retry a fact that can never be applied.
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to apply org lifecycle fact"})
		return
	}
	// Recorded for EVERY fact that got this far, applied or not — including the
	// ones auth cannot materialize (a merge alias) and the ones it refuses (a
	// reversible transition on a tombstoned row, a subject that disagrees with
	// the mirror).
	//
	// A FAILURE TO RECORD FAILS THE REQUEST. Answering 200 with the record
	// missing is exactly the silently-dropped event BS-11 forbids: core would
	// mark the outbox row dispatched and never send it again. 500 instead, so
	// core retries — the materializing writes above are idempotent, so the
	// retry re-asserts the same state and then records it.
	if err := store.RecordOrgLifecycleFact(c, fact, outcome); err != nil {
		log.Error().Err(err).Str("kind", kind).Int64("organization_id", fact.OrgID).
			Msg("org lifecycle fact applied but could not be recorded; answering 503 so core retries")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "failed to record org lifecycle fact"})
		return
	}
	logOrgLifecycleOutcome(kind, fact, outcome)

	c.JSON(http.StatusOK, gin.H{
		"kind":            kind,
		"organization_id": fact.OrgID,
		"subject_version": fact.SubjectVersion,
		"applied":         outcome.Applied,
		"mirror_found":    outcome.MirrorFound,
		"keys_revoked":    outcome.KeysRevoked,
		"refusal":         outcome.Refusal,
	})
}

// recordOrgLifecycleRejection records a refused fact, best-effort.
//
// Best-effort HERE and not for accepted facts, because the two failures differ:
// an accepted fact that cannot be recorded must be retried (the state changed
// and the record is the only trace), whereas a REJECTED fact changed nothing
// and core already holds the durable record in auth_sync_outbox.last_error.
// Escalating this to a 5xx would also convert a permanent rejection into an
// infinite retry, which is the opposite of what a malformed fact needs.
//
// Skipped entirely when there is no org id to key the row on — a row with
// target_id 0 would be unattributable noise.
func recordOrgLifecycleRejection(c *gin.Context, store orgLifecycleStore, fact authpostgres.OrgLifecycleFact, cause error) {
	if fact.OrgID <= 0 {
		return
	}
	outcome := authpostgres.OrgLifecycleOutcome{Refusal: "rejected: " + cause.Error()}
	if err := store.RecordOrgLifecycleFact(c, fact, outcome); err != nil {
		log.Warn().Err(err).Str("kind", fact.Kind).Int64("organization_id", fact.OrgID).
			Msg("could not record a rejected org lifecycle fact; core's outbox holds the durable record")
	}
}

// orgLifecycleFactFrom validates the request and normalizes it into the store
// fact. It is where the two payload shapes (single-subject vs merge) converge.
func orgLifecycleFactFrom(kind string, req orgLifecycleRequest) (authpostgres.OrgLifecycleFact, error) {
	if !isKnownOrgLifecycleKind(kind) {
		// Rejected here, before any write, so an unknown kind can never reach
		// applyOrgLifecycleFact's switch. That switch keeps its own default
		// anyway — the two guards fail in opposite directions, and only the
		// pair makes "no kind is silently applied as something else" true.
		return authpostgres.OrgLifecycleFact{Kind: kind}, errUnknownLifecycleKind
	}
	occurredAt, err := parseOrgLifecycleTime(req.OccurredAt)
	if err != nil {
		return authpostgres.OrgLifecycleFact{Kind: kind}, err
	}
	fact := authpostgres.OrgLifecycleFact{
		Kind:             kind,
		OrgID:            req.OrgID,
		BillingSubjectID: strings.TrimSpace(req.BillingSubjectID),
		SubjectVersion:   req.SubjectVersion,
		OccurredAt:       occurredAt,
		Actor:            strings.TrimSpace(req.Actor),
	}
	if kind == kindOrgMerged {
		// For a merge the subject under transition is the ABSORBED side, so it
		// becomes the fact's primary org and the survivor travels alongside.
		fact.OrgID = req.FromOrgID
		fact.BillingSubjectID = strings.TrimSpace(req.FromBillingSubjectID)
		fact.IntoOrgID = req.IntoOrgID
		fact.IntoBillingSubjectID = strings.TrimSpace(req.IntoBillingSubjectID)
		if fact.IntoOrgID <= 0 || fact.IntoBillingSubjectID == "" {
			return fact, errMissingMergeSurvivor
		}
		if fact.IntoOrgID == fact.OrgID {
			return fact, errSelfMerge
		}
		if !canonicalSubject.MatchString(fact.IntoBillingSubjectID) {
			return fact, errMalformedSubject
		}
		if fact.IntoBillingSubjectID == fact.BillingSubjectID {
			// Two org ids claiming one subject. Either the payload is
			// corrupt or the merge is a self-merge in disguise; both must be
			// refused before anything is tombstoned.
			return fact, errSelfMerge
		}
	}
	if fact.OrgID <= 0 {
		return fact, errMissingOrgID
	}
	if fact.BillingSubjectID == "" {
		// A lifecycle fact with no billing subject is unattributable: BS-1
		// makes public_id the only org identifier a financial row may carry,
		// so a fact that omits it cannot be replayed to billing later.
		return fact, errMissingBillingSubject
	}
	if !canonicalSubject.MatchString(fact.BillingSubjectID) {
		// A non-empty check is not enough. Without the shape check, any string
		// — whitespace, a numeric id, another tenant's identifier — is
		// accepted as the subject a tombstone and a key revocation are
		// attributed to. The store then also cross-checks it against the
		// mirror row's public_id (RefusalSubjectMismatch), so a well-shaped
		// but WRONG subject cannot silently terminalize the wrong org either.
		return fact, errMalformedSubject
	}
	if fact.SubjectVersion <= 0 {
		// The order-carrier of BS-11a. A fact with no version cannot be
		// ordered against any other, so accepting it would put an
		// unorderable row in the ledger that records what auth saw.
		return fact, errMissingVersion
	}
	return fact, nil
}

// applyOrgLifecycleFact is the single canonical translation point from a kind
// to auth's materializing writes. The switch is TOTAL over
// orgLifecycleKinds() — proved by TestOrgLifecycleSwitchIsTotal — and its
// default is an explicit refusal rather than a silent success.
func applyOrgLifecycleFact(c *gin.Context, store orgLifecycleStore, fact authpostgres.OrgLifecycleFact) (authpostgres.OrgLifecycleOutcome, error) {
	switch fact.Kind {
	case kindOrgArchived:
		return store.SetOrganizationMirrorArchived(c, fact.OrgID, fact.BillingSubjectID, true, fact.OccurredAt)
	case kindOrgUnarchived:
		return store.SetOrganizationMirrorArchived(c, fact.OrgID, fact.BillingSubjectID, false, fact.OccurredAt)
	case kindOrgDeleted, kindOrgMerged:
		// Both are terminal for the subject and have the same auth-side
		// materialization: tombstone the mirror row in place and revoke the
		// credentials bound to it, in ONE transaction (see
		// TerminalizeOrganizationMirror for why the two cannot be separate
		// statements). They differ only in what auth CANNOT do — a merge's
		// alias (BS-12) has no table here, so it lives in the audit row
		// RecordOrgLifecycleFact writes.
		//
		// Memberships and rbac_assignments are deliberately untouched.
		// Assignment cleanup at a dead scope is scope.purge's job (R8 — "do
		// not duplicate cleanup in application code"), and the membership row
		// is what keeps a revoked key's history attributable. The org-switcher
		// query already filters on organizations.deleted_at, so a tombstoned
		// org disappears from it without deleting anything.
		return store.TerminalizeOrganizationMirror(c, fact.OrgID, fact.BillingSubjectID, fact.OccurredAt)
	default:
		return authpostgres.OrgLifecycleOutcome{}, errUnknownLifecycleKind
	}
}

func logOrgLifecycleOutcome(kind string, fact authpostgres.OrgLifecycleFact, outcome authpostgres.OrgLifecycleOutcome) {
	event := log.Info()
	switch {
	case outcome.Refusal == authpostgres.RefusalSubjectMismatch:
		// The numeric org id and the canonical subject in one event name
		// DIFFERENT organizations. That is the corruption BS-3 exists to
		// prevent, so it pages rather than being read out of a warn counter.
		event = log.Error()
	case outcome.Refusal != "":
		// A refusal is an operator-visible fact, not a debug line: something
		// tried to reverse a terminal state.
		event = log.Warn()
	case !outcome.MirrorFound:
		// BS-11b's delete-before-create ordering. Expected under
		// at-least-once delivery, worth seeing.
		event = log.Warn()
	}
	event.
		Str("kind", kind).
		Int64("organization_id", fact.OrgID).
		Str("billing_subject_id", fact.BillingSubjectID).
		Int64("subject_version", fact.SubjectVersion).
		Bool("applied", outcome.Applied).
		Bool("mirror_found", outcome.MirrorFound).
		Int64("keys_revoked", outcome.KeysRevoked).
		Str("refusal", outcome.Refusal).
		Msg("org lifecycle fact received")
}

// parseOrgLifecycleTime parses occurred_at.
//
// An ABSENT timestamp falls back to receipt time: the fact is still a fact, and
// refusing it over a missing clock would drop a transition that has already
// happened. A PRESENT-BUT-UNPARSEABLE one is REFUSED, because substituting
// now() for it silently rewrites the fact — the timestamp is stamped into the
// tombstone (deleted_at/archived_at) and into the audit row, so inventing one
// puts a wrong date on a permanent financial record. A malformed value is also
// a producer bug worth surfacing rather than papering over.
func parseOrgLifecycleTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Now().UTC(), nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, errMalformedOccurredAt
	}
	return parsed.UTC(), nil
}
