package postgres

// Store methods for the API-key → org binding and the personal-org
// provisioning intent (billing plan §5 row A2b,
// docs/architecture/billing-subject-contract.md §2–§3).
//
// They live in their own file rather than in store.go for the ordinary
// reason: store.go is already far past the size where a reader can hold it in
// their head, and these methods form one coherent subsystem.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

// organizationPublicID resolves an org's mirrored public_id — the canonical
// billing subject (BS-1). Returns ("", nil) when the org id is zero or the
// mirror row has not arrived yet, so a caller can distinguish "no subject"
// from "lookup failed" without either becoming a request failure.
//
// The mirror can legitimately lag: it is written by core's auth-sync outbox.
// A caller that needs the subject to exist (a mint) must treat the empty
// answer as a refusal; a caller that merely reports it (an identity lookup)
// treats it as unbound.
func (s *Store) organizationPublicID(ctx context.Context, orgID int64) (string, error) {
	if s == nil || orgID <= 0 {
		return "", nil
	}
	// archived_at is filtered as well as deleted_at. An archived org refuses
	// both paid and free admission (contract §1.3), so binding a NEW key to
	// one would mint a credential that cannot serve anything — and PB-2 makes
	// that binding permanent, so the key could never be repaired.
	var publicID string
	err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(public_id, '') FROM organizations
WHERE id = $1 AND deleted_at IS NULL AND archived_at IS NULL`, orgID).Scan(&publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("resolve organization public id: %w", err)
	}
	return strings.TrimSpace(publicID), nil
}

// ResolveOrgBinding returns the billing subject for an org the caller is
// about to be bound to. It is the single place a mint turns a numeric org id
// into a payer, so the BS-2 shape check happens once.
//
// An unresolvable org is an error, not an empty subject: minting a key that
// claims to be bound to an org with no known public_id would produce a
// principal that is bound for RBAC and unbound for billing — a state PB-12
// has no name for and PB-9 would answer 503 on forever.
func (s *Store) ResolveOrgBinding(ctx context.Context, orgID int64) (string, error) {
	subject, err := s.organizationPublicID(ctx, orgID)
	if err != nil {
		return "", err
	}
	if subject == "" {
		return "", ErrOrgSubjectUnresolved
	}
	return subject, nil
}

// ErrOrgSubjectUnresolved is returned when an org exists as a numeric id but
// its mirrored public_id (the billing subject) cannot be read — typically
// because core's auth-sync outbox has not delivered the org yet, or because
// the org is archived and therefore not admissible as a payer.
var ErrOrgSubjectUnresolved = errors.New("organization has no mirrored public_id yet, or is not admissible")

// ErrOrgSubjectMalformed is returned when a value offered as a billing subject
// is not of the canonical form (BS-1). Distinct from Unresolved: this one can
// never become valid by retrying.
var ErrOrgSubjectMalformed = errors.New("billing subject is not a canonical org_<16 hex> identifier")

// BindAPIKey writes the binding on a currently-unbound key. It is the ONLY
// write path for api_keys.organization_id / billing_subject_id after the
// insert, and it is deliberately conditional on the key still being unbound.
//
// The `organization_id IS NULL AND billing_subject_id IS NULL` predicate is
// what makes this safe under concurrency: two racing binds to different orgs
// cannot both win, and the loser is reported as a conflict rather than
// silently overwriting a payer. The immutability TRIGGER in the schema
// is the backstop for everything that does not come through here (a repair
// script, a future admin surface, a mistaken migration).
//
// ok=false means no unbound live key matched. The caller re-reads to decide
// whether that is "already bound" (ErrBindingImmutable), "revoked", or "gone".
func (s *Store) BindAPIKey(ctx context.Context, keyID string, orgID int64, subjectID string) (apikey.Key, bool, error) {
	if s == nil {
		return apikey.Key{}, false, ErrNoCredential
	}
	subjectID = strings.TrimSpace(subjectID)
	if orgID <= 0 || subjectID == "" {
		return apikey.Key{}, false, apikey.ErrOrganizationRequired
	}
	if !billingcontract.ValidBillingSubjectID(subjectID) {
		// Defence in depth against the caller: the DB's shape CHECK would
		// refuse this too, but a constraint violation surfaces as a 500 while
		// this is a precise refusal.
		return apikey.Key{}, false, ErrOrgSubjectMalformed
	}
	if _, err := uuid.Parse(keyID); err != nil {
		// `id = $1::uuid` cannot use the primary-key index unless the value
		// really is a UUID, and a malformed one would raise 22P02 rather than
		// returning no rows. Parse first so a bad id is "no such key".
		return apikey.Key{}, false, nil
	}
	key, err := scanAPIKey(s.db.QueryRowContext(ctx, `
UPDATE api_keys
SET organization_id = $2, billing_subject_id = $3, updated_at = now()
WHERE id = $1::uuid
  AND revoked_at IS NULL
  AND organization_id IS NULL
  AND billing_subject_id IS NULL
RETURNING `+apiKeyColumns, keyID, orgID, subjectID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apikey.Key{}, false, nil
		}
		return apikey.Key{}, false, fmt.Errorf("bind auth api key: %w", err)
	}
	return key, true, nil
}

// RevokeAPIKeysForOrganization terminally revokes every live key bound to the
// org and returns how many it revoked. This is the EXPLICIT revocation path
// Q8 requires: the fail-closed FK (ON DELETE RESTRICT)
// refuses to delete an org while any key still points at it, and this is what
// makes the delete legal again.
//
// Revocation, not un-binding. Un-binding is what the old ON DELETE SET NULL
// did, and it silently converted a paying org's keys into free-tier keys
// (contract BS-8's "known violation"). A revoked key stops working, which is
// the honest outcome of deleting the org that paid for it, and PB-2 means the
// binding survives on the row for audit.
//
// Idempotent: an already-revoked key is not matched, so a redelivered call
// revokes nothing and reports 0. Callers use that to poll for "all clear"
// before deleting the org row.
//
// Bound to ORGANIZATION_ID, not to billing_subject_id: the FK that blocks the
// delete is on the numeric column, so this must clear exactly the rows that
// FK sees. A subject-based query would miss a key bound before the subject
// snapshot column existed and leave the delete permanently refused.
func (s *Store) RevokeAPIKeysForOrganization(ctx context.Context, orgID int64) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	if orgID <= 0 {
		return 0, nil
	}
	// RETURNING the ids rather than only the row count, because the audit trail
	// has to name the individual credentials. An aggregate "revoked: 7" cannot
	// answer the question an investigation actually asks — WHICH keys did this
	// org's deletion kill — and correlating by revoked_at afterwards is
	// inference, not audit: an owner revoking their own key in the same second
	// is indistinguishable from one this path killed.
	//
	// Wrapped in an EXPLICIT transaction so collect-then-check precedes the
	// commit. Run as a bare statement, the UPDATE commits as soon as the server
	// finishes it, and a later Scan or rows.Err failure would then return an
	// error for a revocation that DID happen — with the ids lost, so no audit
	// row is ever written for them. A retry cannot repair that: the endpoint is
	// idempotent, so the second call matches nothing, reports 0, and the keys it
	// actually killed stay unaudited forever. Inside a transaction the same
	// failure rolls the revocation back, and the retry redoes it properly.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin revoke auth api keys for organization: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	rows, err := tx.QueryContext(ctx, `
UPDATE api_keys
SET revoked_at = now(), updated_at = now()
WHERE organization_id = $1 AND revoked_at IS NULL
RETURNING id::text, COALESCE(billing_subject_id, ''), user_id`, orgID)
	if err != nil {
		return 0, fmt.Errorf("revoke auth api keys for organization: %w", err)
	}
	revoked, err := func() ([]revokedKeyRecord, error) {
		defer rows.Close()
		var out []revokedKeyRecord
		for rows.Next() {
			var rec revokedKeyRecord
			if err := rows.Scan(&rec.KeyID, &rec.BillingSubjectID, &rec.UserID); err != nil {
				return nil, fmt.Errorf("scan revoked auth api key: %w", err)
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate revoked auth api keys: %w", err)
		}
		return out, nil
	}()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit revoke auth api keys for organization: %w", err)
	}
	tx = nil
	// Audited after the commit, matching the provisioning path: the revocation
	// is the fact that must survive, and recordAudit is best-effort by contract,
	// so an audit failure must not undo it.
	s.recordAPIKeyRevocations(ctx, orgID, "organization_deleted", revoked)
	return int64(len(revoked)), nil
}

// revokedKeyRecord is one credential a bulk revocation terminated, carrying the
// facts the audit row needs. The binding is captured because it survives
// revocation (PB-2) and is the only thing that says who was paying.
type revokedKeyRecord struct {
	KeyID            string
	BillingSubjectID string
	UserID           int64
}

// recordAPIKeyRevocations appends ONE audit row per revoked key, plus a summary
// row, for a bulk revocation.
//
// Per-key rows are the requirement, not a nicety: revocation driven by an org
// deletion or a failed provisioning intent is a financially-relevant action on
// a specific credential, and an aggregate count cannot establish which
// credentials it touched.
//
// One batched INSERT rather than N calls to recordAudit: the row count is
// unbounded (an org may hold many keys) and this runs on an operator path where
// a per-key round trip would turn a fast revocation into a slow one. It keeps
// recordAudit's best-effort contract — the revocation has already committed, so
// a failed audit write is logged rather than propagated, and the caller is not
// failed for it.
//
// target_kind/target_id stay org-scoped so "what did deleting org N kill" is a
// single indexed query; the key id lives in `after` because api_keys.id is a
// UUID and rbac_audit_log.target_id is a bigint.
func (s *Store) recordAPIKeyRevocations(ctx context.Context, orgID int64, reason string, keys []revokedKeyRecord) {
	if s == nil || len(keys) == 0 {
		return
	}
	afters := make([]string, 0, len(keys))
	for _, key := range keys {
		afters = append(afters, string(jsonObject(map[string]any{
			"api_key_id":         key.KeyID,
			"user_id":            key.UserID,
			"billing_subject_id": key.BillingSubjectID,
			"organization_id":    orgID,
			"reason":             reason,
		})))
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO rbac_audit_log (actor_kind, action, target_kind, target_id, after, reason)
SELECT 'system', 'api_keys.revoked', 'org', $1, a::jsonb, $2
FROM unnest($3::text[]) AS a`, orgID, reason, afters); err != nil {
		log.Warn().Err(err).Int64("organization_id", orgID).Str("reason", reason).
			Int("keys", len(keys)).Msg("per-key revocation audit write failed — revocation committed without audit")
	}
	// The summary row stays: it is what an operator watching the endpoint reads,
	// and it records the count even if the per-key insert above failed.
	s.recordAudit(ctx, auditEntry{
		Action: "api_keys.org_revoked", TargetKind: "org", TargetID: orgID,
		After: jsonObject(map[string]any{"revoked": len(keys), "reason": reason}),
	})
}

// CountLiveAPIKeysForOrganization reports how many live keys still block an
// org deletion. Exposed so the deletion flow can report "N keys must be
// revoked first" instead of surfacing a raw FK violation, and so an operator
// can check before pulling the trigger.
func (s *Store) CountLiveAPIKeysForOrganization(ctx context.Context, orgID int64) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	if orgID <= 0 {
		return 0, nil
	}
	var count int64
	if err := s.db.QueryRowContext(ctx, `
SELECT count(*) FROM api_keys WHERE organization_id = $1 AND revoked_at IS NULL`, orgID).Scan(&count); err != nil {
		return 0, fmt.Errorf("count live auth api keys for organization: %w", err)
	}
	return count, nil
}

// ---------------------------------------------------------------------------
// Provisioning intents
// ---------------------------------------------------------------------------

const provisioningIntentColumns = `id::text, owner_user_id, state, COALESCE(failure_reason, ''),
       COALESCE(organization_id, 0), COALESCE(billing_subject_id, ''), deadline_at,
       state_version, activated_at, created_at, updated_at`

func scanIntent(scanner apiKeyScanner) (orgprovisioning.Intent, error) {
	var out orgprovisioning.Intent
	var state, reason string
	if err := scanner.Scan(
		&out.ID, &out.OwnerUserID, &state, &reason,
		&out.OrganizationID, &out.BillingSubjectID, &out.DeadlineAt,
		&out.StateVersion, &out.ActivatedAt, &out.CreatedAt, &out.UpdatedAt,
	); err != nil {
		return orgprovisioning.Intent{}, err
	}
	out.State = billingcontract.ProvisioningState(state)
	out.FailureReason = billingcontract.ProvisioningFailureReason(reason)
	return out, nil
}

// EnsureLiveProvisioningIntent returns the caller's live intent, creating one
// if none exists. It is the PP-4 convergence point: two concurrent first-key
// creations by the same zero-org user MUST end up on ONE intent (and
// therefore one personal org), never two.
//
// Convergence is enforced by the partial unique index
// uq_auth_org_prov_live_per_user, not by a read-then-write: the loser of the
// race gets a unique violation and re-reads the winner's row. A
// check-then-insert would leave the window that produces two personal orgs
// for one user, which is unrecoverable — BS-4/BS-5 forbid retiring either
// public_id.
func (s *Store) EnsureLiveProvisioningIntent(ctx context.Context, userID int64, deadline time.Time) (orgprovisioning.Intent, error) {
	if s == nil {
		return orgprovisioning.Intent{}, ErrNoCredential
	}
	if userID <= 0 {
		return orgprovisioning.Intent{}, ErrUnknownPrincipal
	}
	if err := s.PreserveOnboardingActiveOrganization(ctx, userID); err != nil {
		return orgprovisioning.Intent{}, err
	}
	if existing, ok, err := s.findLiveProvisioningIntent(ctx, userID); err != nil {
		return orgprovisioning.Intent{}, err
	} else if ok {
		return existing, nil
	}
	// REVIVE an org-bearing intent rather than starting a rival one.
	//
	// This is the durable half of PP-4. The live-intent index only guarantees
	// "one in flight now", so a FAILED intent that had already caused core to
	// mint an org used to leave the door open: the next key creation saw no
	// live intent, created a fresh REQUESTED one, and core minted a SECOND
	// personal org for the same user — unrecoverable, since BS-4/BS-5 forbid
	// retiring either public_id.
	//
	// Reviving also resets the deadline, which matters most for exactly the
	// intent most likely to be here: a FAILED(timeout) one, whose stored
	// deadline is by definition in the past.
	if revived, ok, err := s.reviveOrgBearingIntent(ctx, userID, deadline); err != nil {
		return orgprovisioning.Intent{}, err
	} else if ok {
		return revived, nil
	}

	// A revival MISS is not permission to create. Falling straight through to
	// the INSERT was the remaining way to end up with a rival intent: the CAS
	// misses whenever a concurrent writer has just made the org-bearing intent
	// live or ACTIVE, and the insert then created a second intent — which,
	// while it can never acquire an org (the durable anchor forbids that), does
	// get a PENDING KEY minted against it. That key waits on an intent nobody
	// will ever drive, so it 503s until the reaper revokes it, for a user whose
	// personal org already exists.
	//
	// So converge before creating anything, and only create when the user truly
	// has no anchored intent at all.
	if existing, ok, err := s.convergeOnAnchoredIntent(ctx, userID); err != nil {
		return orgprovisioning.Intent{}, err
	} else if ok {
		return existing, nil
	}

	intent, err := scanIntent(s.db.QueryRowContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at)
VALUES ($1, 'REQUESTED', $2)
RETURNING `+provisioningIntentColumns, userID, deadline.UTC()))
	if err == nil {
		return intent, nil
	}
	if !isUniqueViolation(err) {
		return orgprovisioning.Intent{}, fmt.Errorf("create org provisioning intent: %w", err)
	}
	// Lost the race on the ANCHOR. The winner's row is the one true intent for
	// this user, and it is found by the SAME convergence the CAS miss uses —
	// which is the point: this path used to re-read only the LIVE intent, so an
	// ACTIVE org-bearing winner (whose org exists and is usable) came back as a
	// bare conflict. The caller then retried into the same wall instead of
	// binding to the org it already had.
	existing, ok, ferr := s.convergeOnAnchoredIntent(ctx, userID)
	if ferr != nil {
		return orgprovisioning.Intent{}, ferr
	}
	if !ok {
		// The anchor fired but nothing anchored is visible: the winner left the
		// index's predicate between the two statements — legitimate, and very
		// tight. Report the conflict rather than inserting a second intent.
		return orgprovisioning.Intent{}, orgprovisioning.ErrVersionConflict
	}
	return existing, nil
}

// convergeOnAnchoredIntent answers "which intent does the anchor say this user
// already has", and is the ONE answer every anchor conflict converges on.
//
// Order is load-bearing: LIVE first, then org-bearing. A live intent is the one
// a caller can attach a key to, so it wins when both descriptions could apply;
// an org-bearing ACTIVE one means the personal org already exists, which the
// caller turns into a BINDING rather than a parked key.
//
// ok=false with a nil error means the user has NO anchored intent and a create
// is legitimate. That is the only case in which anything new may be inserted.
//
// Every site that can take the combined anchor's unique violation routes through
// here — the revival CAS miss, the fresh INSERT's 23505, and a transition that
// would drag a second row into the anchor's predicate. They used to answer
// differently (one re-read the org-bearing intent, one re-read only the live
// one, one surfaced a raw constraint violation), which meant the same collision
// produced a bind, a retryable conflict or a 500 depending on which statement
// happened to lose.
func (s *Store) convergeOnAnchoredIntent(ctx context.Context, userID int64) (orgprovisioning.Intent, bool, error) {
	if live, ok, err := s.findLiveProvisioningIntent(ctx, userID); err != nil {
		return orgprovisioning.Intent{}, false, err
	} else if ok {
		return live, true, nil
	}
	existing, ok, err := s.findOrgBearingIntent(ctx, userID)
	if err != nil {
		return orgprovisioning.Intent{}, false, err
	}
	if !ok {
		return orgprovisioning.Intent{}, false, nil
	}
	switch {
	case existing.Live():
		// Raced into liveness after the live read above. Same answer.
		return existing, true, nil
	case billingcontract.ProvisioningUsableForInference(existing.State):
		// The personal org already exists and is usable. Returned as-is so the
		// caller BINDS to it instead of parking a key — see requestPersonalOrg.
		return existing, true, nil
	default:
		// Org-bearing, not live, not ACTIVE — a revival candidate, so the CAS
		// should have matched it. Something moved between the two statements.
		// Report a retryable conflict rather than inventing a rival.
		return orgprovisioning.Intent{}, false, orgprovisioning.ErrVersionConflict
	}
}

// anchorConflict turns a combined-anchor unique violation on a path that CANNOT
// converge into a conflict that NAMES the survivor.
//
// A transition is such a path: its result is "what happened to the intent you
// asked about", so it must not hand back a different one. What it can do is stop
// reporting the collision as a raw constraint violation (a 500 that reads like a
// bug in auth) and report the retryable conflict the caller can act on — which
// is what the reachable case actually is. An operator retry (PP-6) of an
// org-LESS terminal intent is legal for a user whose only intent is that one,
// and refused for a user who has since started another: reviving it would make
// two anchored intents, and the anchor is what stops that.
func (s *Store) anchorConflict(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return orgprovisioning.ErrVersionConflict
	}
	winner, ok, err := s.convergeOnAnchoredIntent(ctx, userID)
	if err != nil {
		return err
	}
	if !ok {
		return orgprovisioning.ErrVersionConflict
	}
	return fmt.Errorf("%w: user %d already holds provisioning intent %s (%s), which the PP-4 anchor reserves",
		orgprovisioning.ErrVersionConflict, userID, winner.ID, winner.State)
}

// reviveOrgBearingIntent returns a non-live intent that already owns an
// organization to REQUESTED with a fresh deadline, so the user's next key
// attaches to the org core already minted for them.
//
// CONCURRENCY. `SELECT ... FOR UPDATE` in the subquery is what makes this a
// compare-and-set, and it is sufficient on its own: after waiting on a
// concurrent writer's lock, PostgreSQL re-evaluates the locked row against the
// subquery's predicate via EvalPlanQual, so a row that has since become live or
// ACTIVE no longer matches and the outer UPDATE touches nothing.
//
// One step of that argument leans on a constraint rather than on the statement,
// so it is worth naming: a locking scan whose EPQ recheck rejects a row may in
// general go on to consider the NEXT candidate, which would defeat the CAS by
// reviving some other row. It cannot here, because
// uq_auth_org_prov_org_per_user (one org-bearing intent per user, ever) means
// the subquery's scan has at most one candidate for a given owner_user_id. The
// plan makes this explicit — the InitPlan's LockRows sits directly on an index
// scan of that very index — so "no other candidate exists" is enforced by the
// schema, not hoped for.
//
// The repeated predicate on the outer UPDATE is DEFENCE IN DEPTH, not an
// independent requirement — it costs nothing and states the invariant where a
// reader of the UPDATE will see it. (Each half was measured against a real
// Postgres on its own: both fix the race, and both tests below still pass with
// either one removed. Neither passes with both removed.)
//
// What was actually broken before was the absence of BOTH: the state test sat
// in an uncorrelated scalar subquery with no locking clause, already evaluated
// by the time the outer UPDATE acquired its lock, so the waiter re-checked only
// `id = <that id>` and clobbered whatever the winner had just set.
//
// The loser matches no row, returns ok=false, and the caller re-reads rather
// than creating a rival intent.
//
// TWO oracles pin this, because the damage has two shapes and only one of them
// is visible in `state`:
//
//   - TestRevivalRacesConcurrentProgression — the winner ADVANCES the intent, so
//     the loser's write is visible as a state regression (ACTIVE dragged back to
//     REQUESTED, deadline reset).
//   - TestConcurrentRevivalsBumpStateVersionOnce — the winner performs the
//     REVIVAL ITSELF, so both writers write the same `state` and the only
//     evidence of a second write is a state_version bumped TWICE and a
//     last-writer-wins deadline_at. That matters beyond tidiness: state_version
//     is the CAS token TransitionProvisioningIntent conditions on, so a spurious
//     bump invalidates the version a concurrent driver is holding and turns its
//     next legal transition into a conflict.
//
// Both fail against the pre-fix query.
//
// `failure_reason = NULL` is required by ck_auth_org_prov_reason_matches_state
// (a live state must carry no reason) and is also correct: the intent is no
// longer failed.
func (s *Store) reviveOrgBearingIntent(ctx context.Context, userID int64, deadline time.Time) (orgprovisioning.Intent, bool, error) {
	intent, err := scanIntent(s.db.QueryRowContext(ctx, `
UPDATE org_provisioning_intents
SET state = 'REQUESTED',
    failure_reason = NULL,
    deadline_at = $2,
    state_version = state_version + 1,
    updated_at = now()
WHERE id = (
  SELECT id FROM org_provisioning_intents
  WHERE owner_user_id = $1
    AND organization_id IS NOT NULL
    AND state NOT IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH', 'ACTIVE')
  ORDER BY id
  LIMIT 1
  FOR UPDATE
)
  AND state NOT IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH', 'ACTIVE')
RETURNING `+provisioningIntentColumns, userID, deadline.UTC()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgprovisioning.Intent{}, false, nil
		}
		if isUniqueViolation(err) {
			// The revived row re-enters the anchor's predicate, so this UPDATE
			// can in principle take the anchor's unique violation too. Reported
			// as a MISS so the caller runs the same convergence a CAS miss does,
			// rather than surfacing a constraint violation from a statement whose
			// whole job is "reuse what already exists".
			return orgprovisioning.Intent{}, false, nil
		}
		return orgprovisioning.Intent{}, false, fmt.Errorf("revive org provisioning intent: %w", err)
	}
	return intent, true, nil
}

// findOrgBearingIntent returns the user's single intent that owns an
// organization, in whatever state it is. The durable anchor index
// (uq_auth_org_prov_org_per_user) guarantees there is at most one, which is
// what lets this answer "does this user already have a personal org?" without
// ambiguity.
func (s *Store) findOrgBearingIntent(ctx context.Context, userID int64) (orgprovisioning.Intent, bool, error) {
	intent, err := scanIntent(s.db.QueryRowContext(ctx, `
SELECT `+provisioningIntentColumns+`
FROM org_provisioning_intents
WHERE owner_user_id = $1 AND organization_id IS NOT NULL
LIMIT 1`, userID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgprovisioning.Intent{}, false, nil
		}
		return orgprovisioning.Intent{}, false, fmt.Errorf("find org-bearing provisioning intent: %w", err)
	}
	return intent, true, nil
}

func (s *Store) findLiveProvisioningIntent(ctx context.Context, userID int64) (orgprovisioning.Intent, bool, error) {
	intent, err := scanIntent(s.db.QueryRowContext(ctx, `
SELECT `+provisioningIntentColumns+`
FROM org_provisioning_intents
WHERE owner_user_id = $1
  AND state IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH')
LIMIT 1`, userID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgprovisioning.Intent{}, false, nil
		}
		return orgprovisioning.Intent{}, false, fmt.Errorf("find live org provisioning intent: %w", err)
	}
	return intent, true, nil
}

// FindProvisioningIntent reads one intent by id.
func (s *Store) FindProvisioningIntent(ctx context.Context, id string) (orgprovisioning.Intent, bool, error) {
	if s == nil {
		return orgprovisioning.Intent{}, false, ErrNoCredential
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return orgprovisioning.Intent{}, false, nil
	}
	// Parse before casting: `id = $1::uuid` uses the primary key, but a
	// malformed value would raise 22P02 instead of reporting "not found",
	// turning a caller's typo into a 500.
	if _, err := uuid.Parse(id); err != nil {
		return orgprovisioning.Intent{}, false, nil
	}
	intent, err := scanIntent(s.db.QueryRowContext(ctx, `
SELECT `+provisioningIntentColumns+`
FROM org_provisioning_intents WHERE id = $1::uuid`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgprovisioning.Intent{}, false, nil
		}
		return orgprovisioning.Intent{}, false, fmt.Errorf("find org provisioning intent: %w", err)
	}
	return intent, true, nil
}

// ListProvisioningIntentsByState returns intents in one state, oldest
// deadline first. This is the seam core polls to find work: "which intents
// are REQUESTED and therefore need an org created".
func (s *Store) ListProvisioningIntentsByState(ctx context.Context, state billingcontract.ProvisioningState, limit int) ([]orgprovisioning.Intent, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	if !billingcontract.ValidProvisioningState(state) {
		return nil, billingcontract.ErrProvisioningUnknownState
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+provisioningIntentColumns+`
FROM org_provisioning_intents
WHERE state = $1
ORDER BY deadline_at ASC, id ASC
LIMIT $2`, string(state), limit)
	if err != nil {
		return nil, fmt.Errorf("list org provisioning intents: %w", err)
	}
	defer rows.Close()
	var out []orgprovisioning.Intent
	for rows.Next() {
		intent, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate org provisioning intents: %w", err)
	}
	return out, nil
}

// TransitionProvisioningIntent applies one validated transition and, as part
// of the SAME transaction, performs the state's side effect on the keys that
// reference the intent:
//
//   - ACTIVE  → write the binding on every unbound key of this intent (PP-3);
//   - BLOCKED / ABANDONED → revoke every live key of this intent (PP-7a).
//
// One transaction is load-bearing in both directions. If the activation
// committed without the binding, the keys would stay pending_org while the
// intent claimed ACTIVE — a key that is permanently 503 and an intent nobody
// will look at again. If the revocation committed without the state change,
// the reverse: keys dead, intent live, and the reaper would try again forever.
//
// The state-machine check itself is NOT here; it is in the domain
// (orgprovisioning.Validate) and runs before this call, so an illegal
// transition never has to be told apart from a constraint violation
// afterwards. What IS here is the conditional on state_version, which is what
// makes a redelivered command a no-op.
func (s *Store) TransitionProvisioningIntent(ctx context.Context, id string, next orgprovisioning.Intent, fromVersion int64) (orgprovisioning.Intent, bool, error) {
	if s == nil {
		return orgprovisioning.Intent{}, false, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return orgprovisioning.Intent{}, false, fmt.Errorf("begin org provisioning transition: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if next.State == billingcontract.ProvisioningRequested {
		if err := preserveOnboardingActiveOrganization(ctx, tx, next.OwnerUserID); err != nil {
			return orgprovisioning.Intent{}, false, err
		}
	}

	reason := any(nil)
	if next.FailureReason != billingcontract.ReasonNone {
		reason = string(next.FailureReason)
	}
	orgID := any(nil)
	if next.OrganizationID != 0 {
		orgID = next.OrganizationID
	}
	subject := any(nil)
	if strings.TrimSpace(next.BillingSubjectID) != "" {
		subject = strings.TrimSpace(next.BillingSubjectID)
	}
	updated, err := scanIntent(tx.QueryRowContext(ctx, `
UPDATE org_provisioning_intents
SET state = $2,
    failure_reason = $3,
    organization_id = COALESCE($4, organization_id),
    billing_subject_id = COALESCE($5, billing_subject_id),
    deadline_at = $7,
    activated_at = CASE WHEN $2 = 'ACTIVE' THEN COALESCE(activated_at, now()) ELSE activated_at END,
    state_version = state_version + 1,
    updated_at = now()
WHERE id = $1::uuid AND state_version = $6
RETURNING `+provisioningIntentColumns,
		id, string(next.State), reason, orgID, subject, fromVersion, next.DeadlineAt.UTC()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgprovisioning.Intent{}, false, nil
		}
		if isUniqueViolation(err) {
			// A transition can move a row INTO the anchor's predicate: PP-6's
			// operator retry takes an org-LESS terminal intent back to REQUESTED,
			// and that is refused when the user has meanwhile acquired another
			// anchored intent. Roll back first — the transaction is aborted, so
			// the convergence read has to run outside it — then report a conflict
			// naming the survivor instead of a raw 23505.
			_ = tx.Rollback()
			tx = nil
			return orgprovisioning.Intent{}, false, s.anchorConflict(ctx, next.OwnerUserID)
		}
		return orgprovisioning.Intent{}, false, fmt.Errorf("transition org provisioning intent: %w", err)
	}

	// Collected inside the transaction, audited after it commits.
	var revokedByIntent []revokedKeyRecord

	switch {
	case billingcontract.ProvisioningUsableForInference(updated.State):
		if err := verifyActivationReadBack(ctx, tx, updated); err != nil {
			return orgprovisioning.Intent{}, false, err
		}

		// Only UNBOUND keys are touched. A key already bound (e.g. a
		// redelivered activation that landed after a version bump) is left
		// alone, which is PB-2 holding even on the repair path.
		if _, err := tx.ExecContext(ctx, `
UPDATE api_keys
SET organization_id = $2, billing_subject_id = $3, updated_at = now()
WHERE provisioning_intent_id = $1::uuid
  AND revoked_at IS NULL
  AND organization_id IS NULL
  AND billing_subject_id IS NULL`, id, updated.OrganizationID, updated.BillingSubjectID); err != nil {
			return orgprovisioning.Intent{}, false, fmt.Errorf("bind keys of activated intent: %w", err)
		}

		// POST-BINDING VERIFICATION, stated as the invariant rather than as a
		// row count: after activation, EVERY live key of this intent must carry
		// EXACTLY the activated org and subject.
		//
		// Counting "rows still lacking a subject" was too weak. It caught the
		// half-populated row the binding UPDATE skips, but it passed a key
		// already bound to a DIFFERENT payer — which the insert-only intent
		// link now prevents, but which this check must not depend on. Asserting
		// the end state instead means any route to a wrong payer inside the
		// intent's key set aborts the activation rather than being blessed by
		// it.
		var mismatched int64
		if err := tx.QueryRowContext(ctx, `
SELECT count(*) FROM api_keys
WHERE provisioning_intent_id = $1::uuid
  AND revoked_at IS NULL
  AND (organization_id IS DISTINCT FROM $2 OR billing_subject_id IS DISTINCT FROM $3)`,
			id, updated.OrganizationID, updated.BillingSubjectID).Scan(&mismatched); err != nil {
			return orgprovisioning.Intent{}, false, fmt.Errorf("verify bound keys of intent: %w", err)
		}
		if mismatched != 0 {
			return orgprovisioning.Intent{}, false, fmt.Errorf(
				"%w: %d live key(s) of intent %s do not carry org %d / subject %q after activation",
				orgprovisioning.ErrKeyBindingInconsistent, mismatched, id,
				updated.OrganizationID, updated.BillingSubjectID)
		}
	case billingcontract.ProvisioningRevokesKey(updated.State, updated.FailureReason):
		// RETURNING the ids for the same reason RevokeAPIKeysForOrganization
		// does: the audit trail must name the credentials a closed intent
		// killed, not just count them. Collected inside the transaction and
		// written after the commit, so an audit failure cannot roll back a
		// revocation that has to happen.
		rows, err := tx.QueryContext(ctx, `
UPDATE api_keys
SET revoked_at = now(), updated_at = now()
WHERE provisioning_intent_id = $1::uuid AND revoked_at IS NULL
RETURNING id::text, COALESCE(billing_subject_id, ''), user_id`, id)
		if err != nil {
			return orgprovisioning.Intent{}, false, fmt.Errorf("revoke keys of closed intent: %w", err)
		}
		revokedByIntent, err = func() ([]revokedKeyRecord, error) {
			defer rows.Close()
			out := revokedByIntent
			for rows.Next() {
				var rec revokedKeyRecord
				if err := rows.Scan(&rec.KeyID, &rec.BillingSubjectID, &rec.UserID); err != nil {
					return nil, fmt.Errorf("scan revoked key of closed intent: %w", err)
				}
				out = append(out, rec)
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("iterate revoked keys of closed intent: %w", err)
			}
			return out, nil
		}()
		if err != nil {
			return orgprovisioning.Intent{}, false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return orgprovisioning.Intent{}, false, fmt.Errorf("commit org provisioning transition: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{
		Action: "org_provisioning.transition", TargetKind: "org", TargetID: updated.OrganizationID,
		After: jsonObject(map[string]any{
			"intent_id": updated.ID, "state": string(updated.State),
			"reason": string(updated.FailureReason), "state_version": updated.StateVersion,
		}),
	})
	// One row per credential the closed intent killed. The reason carries the
	// intent's own failure reason, so an investigation can tell a timeout sweep
	// apart from a BLOCKED subject without joining back to the intent.
	s.recordAPIKeyRevocations(ctx, updated.OrganizationID,
		"provisioning_"+string(updated.FailureReason), revokedByIntent)
	return updated, true, nil
}

// verifyActivationReadBack is PP-3's "positive read-back of both views" on the
// auth side, performed inside the activation transaction.
//
// PP-3 names FOUR facts, and before this only the first two were checked:
//
//  1. the organizations mirror row exists and is admissible (not deleted, not
//     archived);
//  2. its public_id EQUALS the subject the intent recorded;
//  3. the intent owner holds an ACTIVE OWNER MEMBERSHIP of that org;
//  4. the org/owner RBAC ASSIGNMENT exists for them.
//
// (3) and (4) are the half that makes "the auth view is complete" mean
// anything. Without them, activation would bless an org whose mirror row had
// arrived while the membership and RBAC grant — written by the same outbox
// event, but separate rows — had not, handing the user a usable key for an org
// they cannot actually act in.
//
// Every row read here is locked FOR SHARE, and the locks are held to COMMIT
// because we are inside the activation transaction. That is what makes the
// facts STABLE rather than merely observed: a concurrent archive, membership
// removal or grant revocation blocks until activation finishes, instead of
// landing between the check and the binding write.
//
// The distinction in the errors matters to the caller. A public_id
// disagreement is PP-3's `public_id_divergence` — a P1 that must never be
// retried. Missing membership or grant is an incomplete view, which the outbox
// will most likely complete on its own, so it is reported as retryable.
func verifyActivationReadBack(ctx context.Context, tx *sql.Tx, intent orgprovisioning.Intent) error {
	return readBackOwnerView(ctx, tx, intent.OrganizationID, intent.OwnerUserID, intent.BillingSubjectID)
}

// rowQuerier is the sliver of *sql.DB / *sql.Tx the key INSERT needs, so one
// statement serves both the pooled mint and the transactional one.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// readBackOwnerView checks PP-3's four facts about an org and its owner, with
// every row locked FOR SHARE.
//
// It takes a *sql.Tx rather than a rowQuerier ON PURPOSE. Both callers — the
// activation that writes immutable bindings, and the mint that inserts a bound
// key — need the facts to be STABLE THROUGH THEIR OWN COMMIT, not merely
// observed at some earlier instant, and a share lock only lasts as long as the
// transaction holding it. Accepting the pool here would compile, would look
// identical at the call site, and would silently downgrade the guarantee to
// "true a moment ago" — which is exactly the invalidation window that made a
// permanently-unusable immutable binding possible.
func readBackOwnerView(ctx context.Context, tx *sql.Tx, orgID, ownerUserID int64, wantSubject string) error {
	var mirrored string
	err := tx.QueryRowContext(ctx, `
SELECT COALESCE(public_id, '') FROM organizations
WHERE id = $1 AND deleted_at IS NULL AND archived_at IS NULL
FOR SHARE`, orgID).Scan(&mirrored)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// No admissible mirror row: either it has not arrived yet, or the
			// org was archived/deleted. The second case is PP-5's BLOCKED
			// territory and the caller decides; from here both read as "the
			// auth view is not usable".
			return fmt.Errorf("%w: no admissible organizations mirror row for org %d",
				orgprovisioning.ErrReadBackIncomplete, orgID)
		}
		return fmt.Errorf("read back org mirror: %w", err)
	}
	if wantSubject != "" && mirrored != wantSubject {
		// The corruption BS-3 exists to prevent. Never retryable.
		return fmt.Errorf("%w: org %d mirrors %q, expected %q",
			orgprovisioning.ErrSubjectMismatch, orgID, mirrored, wantSubject)
	}

	// Plain SELECT ... FOR SHARE rather than SELECT EXISTS(... FOR SHARE): a
	// locking clause inside an EXISTS sub-select does not reliably lock the
	// candidate row, and an unlocked check is exactly what this function exists
	// to avoid. Absence surfaces as ErrNoRows.
	var membershipID int64
	err = tx.QueryRowContext(ctx, `
SELECT id FROM memberships
WHERE organization_id = $1 AND user_id = $2
  AND status = 'active' AND deleted_at IS NULL AND role_name = 'owner'
FOR SHARE`,
		orgID, ownerUserID).Scan(&membershipID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: user %d holds no active owner membership of org %d",
				orgprovisioning.ErrReadBackIncomplete, ownerUserID, orgID)
		}
		return fmt.Errorf("read back owner membership: %w", err)
	}

	// FACT 4 — the org/owner grant — takes TWO locks, in this order: the ROLE
	// DEFINITION first, then the ASSIGNMENT that references it.
	//
	// Locking only the assignment (which is what `FOR SHARE OF a` on the joined
	// query did) does not lock the whole fact. What makes that row an ORG/OWNER
	// grant is rd.name and rd.scope_kind, and both are mutable: UpdateRole can
	// rename, DeleteRole can remove the definition and let the FK cascade take
	// the assignment with it. Either can commit between the read-back and this
	// transaction's commit, which is the same invalidation window in a different
	// row — and the binding written against it is immutable.
	//
	// The earlier justification for not locking it ("it would serialize every
	// activation against one shared catalog row") does not hold: these are SHARE
	// locks, so concurrent activations and mints do not conflict with each
	// other. Only a writer that actually mutates the role definition waits, and
	// waiting is precisely what it should do.
	//
	// DEFINITION BEFORE ASSIGNMENT is not arbitrary — it is the order every
	// writer in this store already uses, so this cannot deadlock against them:
	//
	//   * org_sync and admin_seed resolve the role definition and then write the
	//     membership/assignment;
	//   * Assign validates the definition's scope_kind and then upserts the
	//     assignment;
	//   * DeleteRole writes the definition and reaches the assignment only
	//     through the FK cascade (parent first, then child);
	//   * RemoveOwner's owner-floor check locks assignments (FOR UPDATE OF a)
	//     and takes NO definition lock at all.
	//
	// No path acquires an assignment lock and then a definition lock, and two
	// concurrent read-backs hold only shared locks, which do not conflict.
	definitionIDs, err := lockOrgOwnerRoleDefinitions(ctx, tx)
	if err != nil {
		return err
	}
	if len(definitionIDs) == 0 {
		// The catalog row the schema seeds is gone. Reported as an
		// incomplete view rather than "no grant": the user's assignment may be
		// perfectly intact, and the operator fix is to the catalog.
		return fmt.Errorf("%w: no org/owner role definition exists to grant ownership of org %d",
			orgprovisioning.ErrReadBackIncomplete, orgID)
	}

	// principal_id is a TEXT column, so the numeric user id is formatted in Go.
	// Passing an int64 and casting in SQL fails at the driver: pgx has no
	// encode plan from int64 to text (OID 25).
	//
	// The role_id is matched against the ids just LOCKED rather than against a
	// fresh sub-select on the same predicate. Under READ COMMITTED each
	// statement takes a new snapshot, so a sub-select could match a definition
	// committed after the lock above — an unlocked row, and therefore one that
	// could still be renamed before this transaction commits.
	var assignmentID int64
	err = tx.QueryRowContext(ctx, `
SELECT a.id
FROM rbac_assignments a
WHERE a.principal_kind = 'user'
  AND a.principal_id = $2
  AND a.scope_kind = 'org'
  AND a.scope_id = $1
  AND a.role_id = ANY($3)
  AND (a.expires_at IS NULL OR a.expires_at > now())
FOR SHARE`,
		orgID, strconv.FormatInt(ownerUserID, 10), definitionIDs).Scan(&assignmentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: user %d has no org/owner RBAC assignment at org %d",
				orgprovisioning.ErrReadBackIncomplete, ownerUserID, orgID)
		}
		return fmt.Errorf("read back owner rbac assignment: %w", err)
	}
	return nil
}

// lockOrgOwnerRoleDefinitions share-locks every role definition that could make
// an assignment an org/owner grant, and returns their ids.
//
// The predicate is deliberately the same one the joined query used (scope_kind
// and name only, no organization_id filter), so this changes what is LOCKED
// without changing what COUNTS as ownership. Ordered by id so that two callers
// take the locks in the same sequence — irrelevant while both are shared, and
// free insurance if a future caller ever needs FOR UPDATE here.
func lockOrgOwnerRoleDefinitions(ctx context.Context, tx *sql.Tx) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id FROM rbac_role_definitions
WHERE scope_kind = 'org' AND name = 'owner'
ORDER BY id
FOR SHARE`)
	if err != nil {
		return nil, fmt.Errorf("lock org/owner role definitions: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan org/owner role definition: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate org/owner role definitions: %w", err)
	}
	return ids, nil
}

// CreateAPIKeyVerifyingOwnerView mints a key bound to an already-provisioned
// personal org, re-proving PP-3's four facts and writing the row in ONE
// transaction under the LOCKING read-back.
//
// Activation proved those facts once, but "once" is not "still": between
// activation and this mint the org may have been archived, the owner's
// membership removed, or their owner grant revoked. The binding written here is
// IMMUTABLE (PB-2), so a key minted against a stale fact can never be repaired —
// the user owns a permanently unusable credential bound to an org they no
// longer belong to.
//
// WHY ONE TRANSACTION, and why locking. Checking first and inserting afterwards
// — even microseconds afterwards, on the same connection — leaves an
// INVALIDATION WINDOW: the check passes, the archive/removal/revocation commits,
// and the INSERT then writes a permanent binding to facts that stopped being
// true while it was in flight. Proving them under FOR SHARE inside the
// transaction that does the INSERT closes it by construction. There is no
// interleaving left to get right: a concurrent invalidation either commits
// BEFORE the read-back (which then sees it and refuses) or BLOCKS on the share
// locks until this transaction commits.
//
// The cost is that org-administration rows are share-locked for the duration of
// one INSERT. That is confined to this path — the ordinary membership-resolved
// mint still goes through CreateAPIKey and locks nothing — and this path only
// runs while a user's personal-org membership is invisible to sole-org
// resolution, which is rare and transient.
//
// On any failure NOTHING is written: the transaction rolls back, so the refusal
// costs the caller a generated secret that never became a credential.
func (s *Store) CreateAPIKeyVerifyingOwnerView(ctx context.Context, key apikey.Key) (apikey.Key, error) {
	if s == nil {
		return apikey.Key{}, ErrNoCredential
	}
	subject := strings.TrimSpace(key.BillingSubjectID)
	if key.OrganizationID <= 0 || key.UserID <= 0 || subject == "" {
		// A caller reaching here without a resolved org/owner/subject triple has
		// nothing for the read-back to prove. Refused as an incomplete view
		// rather than attempted, so it cannot degrade into an unbound insert.
		return apikey.Key{}, fmt.Errorf("%w: org %d / user %d / subject %q",
			orgprovisioning.ErrReadBackIncomplete, key.OrganizationID, key.UserID, subject)
	}
	if strings.TrimSpace(key.ProvisioningIntentID) != "" {
		// The insert guard would refuse this shape anyway (a key may not carry
		// both an intent and a binding); refusing here names the reason instead
		// of surfacing a constraint violation as a 500.
		return apikey.Key{}, fmt.Errorf("%w: a key bound at mint may not also carry provisioning intent %s",
			apikey.ErrInvalidRequest, key.ProvisioningIntentID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return apikey.Key{}, fmt.Errorf("begin verified api key mint: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	// The share locks this takes are held to COMMIT — i.e. across the INSERT
	// below — which is the whole point of doing it here.
	if err := readBackOwnerView(ctx, tx, key.OrganizationID, key.UserID, subject); err != nil {
		return apikey.Key{}, err
	}
	created, err := insertAPIKey(ctx, tx, key)
	if err != nil {
		return apikey.Key{}, err
	}
	if err := tx.Commit(); err != nil {
		return apikey.Key{}, fmt.Errorf("commit verified api key mint: %w", err)
	}
	tx = nil
	return created, nil
}

// ExpireProvisioningIntents drives every live intent past its deadline to
// FAILED(timeout) (PP-5). The key revocation that PP-5 requires happens inside
// TransitionProvisioningIntent's transaction, because
// ProvisioningRevokesKey(FAILED, timeout) is true — this function does not
// revoke separately.
//
// That is load-bearing rather than tidy. An earlier version applied the
// transition and then revoked in a SECOND statement outside the transaction,
// which left a permanent hole: a crash between the two commits an intent in
// FAILED with its keys still live, and because the intent is no longer live the
// next sweep never re-examines it. The key then answers 403 forever while
// reporting `status: active` in the owner's key list — precisely the
// indistinguishable-from-working credential PP-7a exists to prevent.
func (s *Store) ExpireProvisioningIntents(ctx context.Context, now time.Time, limit int) ([]orgprovisioning.Intent, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+provisioningIntentColumns+`
FROM org_provisioning_intents
WHERE state IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH')
  AND deadline_at < $1
ORDER BY deadline_at ASC
LIMIT $2`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("scan expired org provisioning intents: %w", err)
	}
	expired, err := func() ([]orgprovisioning.Intent, error) {
		defer rows.Close()
		var out []orgprovisioning.Intent
		for rows.Next() {
			intent, scanErr := scanIntent(rows)
			if scanErr != nil {
				return nil, scanErr
			}
			out = append(out, intent)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate expired org provisioning intents: %w", err)
		}
		return out, nil
	}()
	if err != nil {
		return nil, err
	}

	closed := make([]orgprovisioning.Intent, 0, len(expired))
	for _, intent := range expired {
		req := orgprovisioning.Transition{
			ExpectedVersion: intent.StateVersion,
			State:           billingcontract.ProvisioningFailed,
			Reason:          billingcontract.ReasonTimeout,
		}
		if err := orgprovisioning.Validate(intent, req); err != nil {
			// Raced with a concurrent transition; the next sweep re-reads.
			continue
		}
		// No retry deadline: this transition CLOSES the intent, it does not
		// revive one, so the stored deadline is left as the historical record
		// of what was missed.
		next := orgprovisioning.Merge(intent, req, now.UTC(), time.Time{})
		updated, ok, err := s.TransitionProvisioningIntent(ctx, intent.ID, next, intent.StateVersion)
		if err != nil {
			return closed, err
		}
		if !ok {
			continue
		}
		closed = append(closed, updated)
	}
	return closed, nil
}

// ---------------------------------------------------------------------------
// Migration-window observability
// ---------------------------------------------------------------------------

// LegacyBindingCutover returns the instant the schema declared the
// binding mandatory. Every key created before it with no binding is
// grandfathered (free-models-only, PB-3); a key created at or after it with
// no binding and no intent is a BUG.
func (s *Store) LegacyBindingCutover(ctx context.Context) (time.Time, error) {
	if s == nil {
		return time.Time{}, ErrNoCredential
	}
	var cutover time.Time
	if err := s.db.QueryRowContext(ctx,
		`SELECT legacy_cutover_at FROM api_key_binding_policy WHERE id = 1`).Scan(&cutover); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("read api key binding policy: %w", err)
	}
	return cutover, nil
}

// UnboundAPIKeyCounts reports the size of the grandfathered population and,
// separately, the number of post-cutover unbound keys.
//
// The split is the whole value of the query. PB-1a describes two populations
// with OPPOSITE handling: `legacy` is a backlog to drain and may only shrink
// (PB-4), while `postCutover` must be ZERO — a non-zero value means either a
// rolling deploy is in flight (transient, expected) or the mandatory-binding
// path has a hole (a bug). One combined counter could not tell those apart,
// and would go up for a benign reason and stay up for a serious one.
func (s *Store) UnboundAPIKeyCounts(ctx context.Context) (legacy, postCutover int64, err error) {
	if s == nil {
		return 0, 0, ErrNoCredential
	}
	err = s.db.QueryRowContext(ctx, `
SELECT
  count(*) FILTER (WHERE k.created_at < p.legacy_cutover_at),
  count(*) FILTER (WHERE k.created_at >= p.legacy_cutover_at)
FROM api_keys k
CROSS JOIN api_key_binding_policy p
WHERE p.id = 1
  AND k.revoked_at IS NULL
  AND k.billing_subject_id IS NULL
  AND k.provisioning_intent_id IS NULL`).Scan(&legacy, &postCutover)
	if err != nil {
		return 0, 0, fmt.Errorf("count unbound auth api keys: %w", err)
	}
	return legacy, postCutover, nil
}
