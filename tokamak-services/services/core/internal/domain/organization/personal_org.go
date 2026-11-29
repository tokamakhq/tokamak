package organization

// Personal-org provisioning: core's half of the handshake described in
// docs/architecture/billing-subject-contract.md §2 (PP-1 … PP-8).
//
// Core owns organizations and mints the immutable public_id (PP-1). Auth
// records the INTENT and drives nothing; core creates the org and reports the
// facts back through auth's internal transition endpoint. The driver that does
// the reporting lives in domain/orgprovisioning.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
)

const (
	// PersonalOrgSlugPrefix is the prefix PersonalOrgSlug mints.
	//
	// It is NO LONGER the marker. PP-8 asks for `is_personal = true` on the core
	// row so billing can apply personal-tier policy "without pattern-matching
	// names or slugs", and the schema added exactly that column plus
	// PP-4's `UNIQUE (owner_id) WHERE is_personal` guard. Organization.IsPersonal
	// is the answer; IsPersonalOrg reads it first and falls back to the slug
	// SHAPE (not the bare prefix) only for a row the schema's backfill somehow
	// missed. Consumers outside this package should read the column.
	//
	// The slug is still a SAFE secondary marker — it is derived from the intent
	// id, carries no user input, and organizations.slug is UNIQUE — but only
	// when matched on its full `personal-<32 hex>` shape. An earlier version of
	// this comment claimed a user naming their org "personal-…" would slugify
	// to something else entirely. That was wrong: CreateOrganization slugifies
	// the name and appends 8 hex characters, so a customer's org called
	// "Personal" gets the slug `personal-1a2b3c4d`, which shares the prefix and
	// differs only in length. IsPersonalOrgSlug therefore matches the exact
	// shape, and the schema backfill does the same.
	PersonalOrgSlugPrefix = "personal-"

	// PersonalOrgName is the display name every personal org gets. Names are
	// not unique, so this carries no invariant — the slug does.
	PersonalOrgName = "Personal"

	// personalOrgTemplate is the feature preset. api_only: a personal org
	// exists to own an API key, not to be a workspace.
	personalOrgTemplate = OrgTemplateAPIOnly
)

// intentIDShape is the set of characters an intent id may contribute to a
// slug. Auth's intent id is a UUID; anything outside this set means the id is
// not what we think it is, and deriving a slug from it anyway would produce a
// key we could not reproduce on the retry.
var intentIDShape = regexp.MustCompile(`^[0-9a-f-]{32,40}$`)

// intentHexShape is what the id must reduce to once its dashes are gone: the
// UUID's 32 hex digits, exactly. intentIDShape alone is a character-set check
// and admits ids that strip to 28 or 40 hex digits, and a slug built from one
// of those would carry the personal prefix while failing personalSlugShape —
// so IsPersonalOrgSlug, the schema backfill and the mint would disagree about
// whether the org is personal. Refusing here keeps the three in step: every
// slug PersonalOrgSlug can emit has exactly the shape the other two test for.
var intentHexShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// PersonalOrgSlug derives the deterministic slug for one provisioning intent.
//
// DETERMINISM IS THE IDEMPOTENCY MECHANISM, and it is worth being explicit
// about why it has to live in the slug rather than anywhere more obvious.
// Core has nowhere to record "intent X → org Y": that would be a table, and a
// table is a migration. The intent row in AUTH holds the mapping, but only
// from PROVISIONED_CORE onward — and the window this has to close is exactly
// the one before that transition lands, where core has created an org and
// crashed.
//
// organizations.slug is UNIQUE. Deriving it from the intent
// id therefore makes the database itself the idempotency key: the second
// attempt either finds the row or is refused by the constraint, and in both
// cases the same org is returned. No second public_id is ever minted, which is
// BS-4 applied to the crash path and PP-6 applied to the operator-retry path.
func PersonalOrgSlug(intentID string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(intentID))
	if !intentIDShape.MatchString(normalized) {
		return "", errInvalidIntentID
	}
	hex := strings.ReplaceAll(normalized, "-", "")
	if !intentHexShape.MatchString(hex) {
		return "", errInvalidIntentID
	}
	return PersonalOrgSlugPrefix + hex, nil
}

// personalSlugShape is the exact slug PersonalOrgSlug produces: the prefix and
// the intent UUID's 32 hex digits. A user-named org's slug — slugify(name)
// plus 8 hex — can share the prefix but never this length.
//
// This regex and intentHexShape are two halves of one contract, and migration
// the schema's backfill (`slug ~ '^personal-[0-9a-f]{32}$'`) is the third copy.
// Widen one and the others must follow, or a slug the mint produces stops
// being recognised as personal.
var personalSlugShape = regexp.MustCompile(`^personal-[0-9a-f]{32}$`)

// IsPersonalOrgSlug reports whether a slug was minted by PersonalOrgSlug.
//
// Belt-and-braces only: prefer IsPersonalOrg, which reads the schema column.
func IsPersonalOrgSlug(slug string) bool {
	return personalSlugShape.MatchString(slug)
}

// IsPersonalOrg reports whether org is a personal organization.
//
// The column is authoritative. The slug shape is consulted
// only when the column says false, for a row the backfill did not reach — which
// cannot happen on a database that ran the schema, but costs nothing to keep and
// makes the marker robust to a hand-edited row. It never overrides a TRUE
// column with a false slug answer, and a personal org always has both.
func IsPersonalOrg(org *Organization) bool {
	if org == nil {
		return false
	}
	return org.IsPersonal || IsPersonalOrgSlug(org.Slug)
}

var errInvalidIntentID = &intentIDError{}

type intentIDError struct{}

func (*intentIDError) Error() string {
	return "provisioning intent id is not a uuid; refusing to derive an organization slug from it"
}

// FindOrganization reads one organization by id, returning (nil, nil) when
// there is none.
//
// Distinct from the internal requireOrg, which turns a missing row into a
// not-found error. The provisioning read-back must tell "the org is gone"
// (BLOCKED — not admissible, no retry will help) from "the read failed"
// (transient — retry next cycle), and an error that means both is an error
// that forces the driver to guess.
func (s *Service) FindOrganization(ctx context.Context, id uint) (*Organization, error) {
	if s == nil || s.store == nil || id == 0 {
		return nil, nil
	}
	return s.store.GetOrganizationByID(ctx, id)
}

// EnsurePersonalOrganization returns the personal org for one provisioning
// intent, creating it on first call.
//
// Idempotent on intentID, by three layers in order of precedence:
//
//  1. the lookup below finds an org already minted for this intent;
//  2. failing that, the INSERT is refused by the unique slug constraint when a
//     concurrent driver won the race, and the lookup is retried;
//  3. the owner grant is an upsert, so a crash between the insert and the
//     grant is repaired by the next call rather than leaving an owner-less org.
//
// Layer 2 matters because two core replicas can poll the same REQUESTED
// intent: the dispatch lock serializes outbox DRAINING, not this driver, and
// two orgs for one intent is unrecoverable (BS-4/BS-5 forbid retiring either
// public_id, so the user would permanently own two personal orgs with their
// spend split across both).
//
// EVERY resolved org is confirmed personal before the owner grant, on all
// three paths. Layer 2 gets it by construction (the slug it looks up is the
// one PersonalOrgSlug derived), layer 3 filters on it, and layer 1 asserts it —
// see the guard below for why layer 1 refuses rather than recovering.
func (s *Service) EnsurePersonalOrganization(ctx context.Context, intentID string, ownerUserID uint, knownOrgID uint) (*Organization, error) {
	if ownerUserID == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"owner user_id is required to provision a personal organization", nil,
			"9a1c4e7b-2d38-4f65-b0a9-6c47d15e8f30")
	}
	slug, err := PersonalOrgSlug(intentID)
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			err.Error(), err, "3f6b8d02-5a41-4c97-8e2d-b70914c6a5e8")
	}

	// 1. The org the INTENT already names wins over everything else. A PP-6
	//    operator retry carries it, and resolving a different row for such an
	//    intent would mint or adopt a second subject for a handshake that has
	//    already published one (BS-4).
	if knownOrgID != 0 {
		existing, err := s.store.GetOrganizationByID(ctx, knownOrgID)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			// CONFIRM IT IS PERSONAL BEFORE GRANTING OWNERSHIP. This branch is
			// the only one of the three that resolves an org by RAW NUMERIC ID
			// — layer 2 is safe by construction (it looks up the intent's own
			// derived slug) and layer 3 returns only a personal org whose
			// owner_id already names this user — so it is the only one where a
			// wrong id reaches reconcilePersonalOrg, which grants ownerUserID
			// RBAC OWNER.
			//
			// The id is only as trustworthy as the auth intent row it came
			// from. A corrupted row, a bad backfill, or a future admin-edit
			// path over auth's intent store would each turn this into "grant an
			// arbitrary user ownership of an arbitrary organization", silently.
			// The whole rest of this file is defence in depth against exactly
			// that class of mistake; this branch was the hole in it.
			//
			// REFUSED, not recovered. Falling through to the slug/owner
			// lookups would mint or adopt a DIFFERENT org for an intent that
			// has already published one, which is the BS-4 violation step 1
			// exists to prevent — a second public_id neither BS-4 nor BS-5
			// lets us retire. So this is a hard error, matching the sibling
			// "intent names an org core does not have" refusal in
			// orgprovisioning.Driver.ensureOrg.
			//
			// The driver turns it into FAILED(core_insert): the reason
			// vocabulary is closed (PP-5) and from REQUESTED that is the only
			// legal non-timeout terminal (`transitions[REQUESTED]` is
			// {PROVISIONED_CORE, FAILED}, and BLOCKED is reachable only from
			// PROVISIONED_BOTH/ACTIVE per §2.2). It does NOT revoke the user's
			// key (RevokesKey is false for core_insert), so the intent stays
			// operator-retryable under PP-6 once the row is corrected. Recorded
			// as a contract gap: `core_insert` literally asserts "no core row
			// was written", which is not true here — the row exists, it is just
			// not ours. The log line below is what actually tells the operator
			// what happened.
			if err := s.assertNamedOrgBelongsToThisHandshake(ctx, intentID, slug, ownerUserID, existing); err != nil {
				return nil, err
			}
			return s.reconcilePersonalOrg(ctx, existing, ownerUserID)
		}
		// Fall through: the caller already checks for this and reports it, but
		// resolving by slug/owner is still the right recovery if it happens.
	}

	// 2. Already minted for THIS intent.
	if existing, err := s.store.GetOrganizationBySlug(ctx, slug); err != nil {
		return nil, err
	} else if existing != nil {
		// A ROW UNDER THIS INTENT'S SLUG CAN BE THE LOSER of the PP-4 owner race
		// described at step 3: two replicas both read "no personal org" and both
		// inserted, and this one's owner-column write was refused by
		// uq_organizations_personal_owner. It has the owner's membership and no
		// owner_id. Reconciling it would re-run recordPersonalOwner against the
		// same index and lose again, every cycle, until DeadlineAt failed the
		// intent — while the user kept two live personal orgs. The org the
		// owner already holds is the one this intent converges on, and the
		// loser is archived so it stops being a second personal org in the
		// switcher (its public_id is never retired; BS-4/BS-5).
		if existing.OwnerID == nil {
			winner, werr := s.findPersonalOrgForOwner(ctx, ownerUserID)
			if werr != nil {
				return nil, werr
			}
			if winner != nil && winner.ID != existing.ID && winner.OwnerID != nil && *winner.OwnerID == ownerUserID {
				log.Warn().
					Str("intent_id", intentID).
					Uint("loser_org_id", existing.ID).
					Uint("winner_org_id", winner.ID).
					Uint("owner_user_id", ownerUserID).
					Msg("[organization-service] this intent's personal org lost the PP-4 owner race; " +
						"converging on the owner's existing personal org and archiving the loser")
				// THE ARCHIVE IS PART OF THE CONVERGENCE, not a courtesy. Once the
				// winner is reconciled the driver advances the intent past REQUESTED
				// and this path never runs for it again — so an archive failure that
				// was merely logged left a live duplicate personal org in the switcher
				// with nothing scheduled to retire it. Reported as INCOMPLETE instead,
				// which holds the intent at REQUESTED for the next cycle to retry, the
				// same way the owner-grant failure below is held.
				if !existing.IsArchived() {
					if _, aerr := s.setArchived(ctx, existing.ID, true); aerr != nil {
						return nil, fmt.Errorf("%w: archive of the losing personal org %d failed: %w",
							ErrPersonalOrgIncomplete, existing.ID, aerr)
					}
				}
				return s.reconcilePersonalOrg(ctx, winner, ownerUserID)
			}
		}
		return s.reconcilePersonalOrg(ctx, existing, ownerUserID)
	}

	// 3. Already minted for this OWNER by a different intent.
	//
	//    PP-4 requires two concurrent first-key creations by the same zero-org
	//    user to converge on ONE personal org. They normally produce two
	//    DIFFERENT intent ids, so the per-intent slug of step 2 does not
	//    converge them — each would mint its own org, and BS-4/BS-5 forbid
	//    retiring either public_id, so the user would permanently own two
	//    personal orgs with their spend split across both.
	//
	//    The DURABLE enforcement lives in the schema:
	//    uq_organizations_personal_owner is PP-4's `UNIQUE (owner_id) WHERE
	//    is_personal`, so two replicas that both read "no personal org" and
	//    both insert are caught when the second one writes its owner column
	//    (recordPersonalOwner) — the loser reports ErrPersonalOrgIncomplete
	//    and is held at REQUESTED. Its next cycle does NOT reach this lookup:
	//    the driver never persisted an org id for it, so step 2's per-intent
	//    slug finds the loser's own owner-less row first. That is why step 2
	//    checks for exactly this shape (a row with no owner_id while the owner
	//    already holds a personal org), archives the loser and converges on
	//    the winner there. This lookup therefore closes the COMMON case
	//    cheaply; the index catches the race; step 2 resolves it. Auth's own
	//    `uq_auth_org_prov_anchor_per_user` (one intent per user may ever hold
	//    an org) is the third layer, on the intent side.
	//
	//    SAFE TO RECONCILE WITHOUT A FURTHER CHECK only because the lookup
	//    returns a personal org whose owner_id ALREADY names this user, so the
	//    owner grant below re-asserts a fact rather than creating one. It must
	//    not be widened to "a personal org this user is a member of": a user
	//    invited as a plain member into someone else's personal org would then
	//    arrive here with their own first-key intent and be made its owner.
	if existing, err := s.findPersonalOrgForOwner(ctx, ownerUserID); err != nil {
		return nil, err
	} else if existing != nil {
		log.Info().
			Str("intent_id", intentID).
			Uint("org_id", existing.ID).
			Uint("owner_user_id", ownerUserID).
			Msg("[organization-service] owner already has a personal organization; reusing it (PP-4)")
		return s.reconcilePersonalOrg(ctx, existing, ownerUserID)
	}

	features, err := featuresForTemplate(ctx, personalOrgTemplate)
	if err != nil {
		return nil, err
	}
	org := &Organization{
		PublicID: NewPublicID(PublicIDPrefix),
		Name:     PersonalOrgName,
		Slug:     slug,
		// No auto-enrollment domains, same reasoning as CreateOrganization:
		// the table's default would silently enroll every user whose email
		// matches a company domain into somebody else's personal org.
		AllowedEmailDomains: []string{},
		EnabledFeatures:     features,
		// PP-8: the column, not the slug, is what marks this org personal.
		IsPersonal: true,
	}
	// The provisioning driver has no session, so the actor on the lifecycle fact
	// is the owner the org is being minted for — the same attribution
	// CreateOrganizationForUser stamps for a self-serve create.
	if actorFrom(ctx) == ActorUnknown {
		ctx = WithActor(ctx, strconv.FormatUint(uint64(ownerUserID), 10))
	}
	// The org row and the billing lifecycle fact commit together, exactly as
	// CreateOrganization does (A0 BS-16): a crash between them would lose the
	// fact permanently and billing would never provision this org's wallet —
	// which for a PERSONAL org means the intent can never reach ACTIVE, because
	// PP-3's third read-back asks billing for exactly that wallet.
	//
	// This is the call organization_admin.go promised when it passed
	// isPersonal=false ("D2's personal-org provisioning is a different entry
	// point and will pass true from there"). It is the same outbox path; the
	// only difference is the flag, which billing uses to pick the personal
	// enrolment policy (BS-16) instead of pattern-matching the slug (PP-8).
	if err := s.withinTx(ctx, func(txCtx context.Context) error {
		if err := s.store.CreateOrganization(txCtx, org); err != nil {
			return err
		}
		return s.emitBillingLifecycle(txCtx, func(e BillingLifecycleEmitter) error {
			return e.OrgCreated(txCtx, org.PublicID, time.Now().UTC(), actorFrom(txCtx), true)
		})
	}); err != nil {
		// A lost race on the unique slug: another replica inserted this
		// intent's org between our lookup and our INSERT. Re-read rather than
		// surface the constraint violation — the org the other driver created
		// IS the right answer for this intent.
		//
		// The re-read is what makes this branch safe for ANY insert error, not
		// just a uniqueness violation: it only adopts a row when one actually
		// exists under this intent's slug. A genuine non-uniqueness failure
		// (a bad column, a dead connection) finds nothing and falls through to
		// the original error, so nothing is swallowed.
		if existing, lookupErr := s.store.GetOrganizationBySlug(ctx, slug); lookupErr == nil && existing != nil {
			log.Info().Str("intent_id", intentID).Uint("org_id", existing.ID).
				Msg("[organization-service] personal org already created by a concurrent driver; reusing it")
			return s.reconcilePersonalOrg(ctx, existing, ownerUserID)
		}
		return nil, err
	}
	// From here the ROW EXISTS. Everything below is work AROUND it, so a
	// failure must not be reported as a failed insert — see ErrPersonalOrgIncomplete.
	if err := s.syncOrganization(ctx, org); err != nil {
		return org, fmt.Errorf("%w: org.upsert enqueue failed for org %d: %w",
			ErrPersonalOrgIncomplete, org.ID, err)
	}
	if _, err := s.upsertMemberForOrg(ctx, org.ID, ownerUserID, RoleAdmin, "owner"); err != nil {
		// Same treatment as CreateOrganizationForUser: archive rather than
		// leave a live org with no owner, which already violates the
		// owner-floor invariant (R8). The org row survives, so the next
		// attempt reuses it — and per PP-7 the wallet that org.created will
		// eventually create sits DISABLED with a zero balance, which is not an
		// orphan and not a liability.
		if _, archiveErr := s.setArchived(ctx, org.ID, true); archiveErr != nil {
			log.Error().Err(archiveErr).Uint("org_id", org.ID).
				Msg("[organization-service] failed to archive personal org after owner-grant failure")
		}
		return org, fmt.Errorf("%w: owner grant failed for org %d: %w",
			ErrPersonalOrgIncomplete, org.ID, err)
	}
	if err := s.recordPersonalOwner(ctx, org, ownerUserID); err != nil {
		return org, err
	}
	return org, nil
}

// recordPersonalOwner keeps organizations.owner_id in step with the RBAC owner
// grant (R8: "every write that grants the RBAC owner role must keep that column
// in step"). The earlier provisioning path never wrote it, which is why that
// migration backfills it from the roster.
//
// It is also where PP-4's DURABLE convergence bites: uq_organizations_personal_owner
// refuses a second personal org for the same owner. A refusal here means this
// user already owns a different personal org that the membership lookup did not
// see — an owner-grant failure on THAT org, most likely — and is reported as
// incomplete (held, retried, alerting on age) rather than as a failed insert,
// because the row very much exists.
func (s *Service) recordPersonalOwner(ctx context.Context, org *Organization, ownerUserID uint) error {
	if org.OwnerID != nil && *org.OwnerID == ownerUserID {
		return nil
	}
	if err := s.store.SetOrganizationOwner(ctx, org.ID, ownerUserID); err != nil {
		return fmt.Errorf("%w: owner column write failed for org %d (PP-4 guard refuses a second personal org for user %d?): %w",
			ErrPersonalOrgIncomplete, org.ID, ownerUserID, err)
	}
	owner := ownerUserID
	org.OwnerID = &owner
	return nil
}

// ErrPersonalOrgIncomplete reports that the personal org ROW EXISTS but the
// work around it did not finish.
//
// The distinction is not cosmetic. A failed INSERT means no row and therefore
// no wallet (PP-7), and the provisioning intent should be failed as
// `core_insert`. A failure AFTER the insert means the row is live and the
// handshake should be retried — reporting it as `core_insert` would tell an
// operator to look for a missing organization that is in fact present, which is
// the PP-5a class of mislabelling defect.
var ErrPersonalOrgIncomplete = errors.New("personal organization exists but its sync work is incomplete")

// reconcilePersonalOrg re-asserts everything the create path does besides the
// INSERT, for an org that already exists.
//
// This is the resume path, and it has to do MORE than confirm the row. The
// create path performs three writes — the row, the org.upsert snapshot, and the
// owner grant — and a crash between any two leaves work that nothing else picks
// up. An earlier version only re-asserted the grant, so an org whose snapshot
// enqueue had failed stayed permanently invisible to auth: PP-3's read-back
// could never pass and the intent sat at PROVISIONED_CORE until its deadline.
//
// Both writes are idempotent — the snapshot is an upsert on the auth side and
// upsertMemberForOrg is an upsert — so re-asserting them on every call is safe
// and costs one outbox row each.
func (s *Service) reconcilePersonalOrg(ctx context.Context, org *Organization, ownerUserID uint) (*Organization, error) {
	if org == nil {
		return nil, nil
	}
	if err := s.syncOrganization(ctx, org); err != nil {
		return org, fmt.Errorf("%w: org.upsert re-enqueue failed for org %d: %w",
			ErrPersonalOrgIncomplete, org.ID, err)
	}
	if _, err := s.upsertMemberForOrg(ctx, org.ID, ownerUserID, RoleAdmin, "owner"); err != nil {
		return org, fmt.Errorf("%w: owner grant re-assert failed for org %d: %w",
			ErrPersonalOrgIncomplete, org.ID, err)
	}
	if err := s.recordPersonalOwner(ctx, org, ownerUserID); err != nil {
		return org, err
	}
	// UN-ARCHIVE A HEALED ORG, or the retry that fixed it strands the intent.
	//
	// EnsurePersonalOrganization archives an org whose owner grant failed, so a
	// half-built personal org never appears in the switcher. When the cause is
	// transient the very next poll re-asserts both writes above and succeeds —
	// but the row is still archived, and `handleProvisionedCore`'s admissibility
	// check reads `Archived == true` and permanently fails the intent through
	// `notAdmissible`. An operator then has to unarchive by hand an org whose
	// only problem resolved itself.
	//
	// Both writes above have just succeeded, and the caller has already proven
	// this org belongs to this handshake (layer 1 via
	// assertNamedOrgBelongsToThisHandshake, layers 2 and 3 by construction), so
	// the archive is known-stale at this point rather than merely suspected.
	//
	// Ordered LAST deliberately: unarchiving before the grant is re-asserted
	// would expose an org in the switcher that auth may still refuse.
	if org.IsArchived() {
		if err := s.store.SetOrganizationArchived(ctx, org.ID, false); err != nil {
			return org, fmt.Errorf("%w: unarchive of healed org %d failed: %w",
				ErrPersonalOrgIncomplete, org.ID, err)
		}
		updated, err := s.store.GetOrganizationByID(ctx, org.ID)
		if err != nil {
			// THE UNARCHIVE HAS COMMITTED. Returning the snapshot we came in with
			// would hand the caller a pointer that still says ARCHIVED for a row the
			// database now holds live, and `handleProvisionedCore` reads that flag
			// to decide admissibility — so a transient re-read failure would
			// terminalize the intent for an org that is, at this moment, fine. The
			// caller gets what is now true: the same org, no longer archived, and
			// the error tells the driver to retry the mirror.
			live := *org
			live.ArchivedAt = nil
			return &live, fmt.Errorf("%w: re-read after unarchiving org %d failed: %w",
				ErrPersonalOrgIncomplete, org.ID, err)
		}
		// The mirror has to learn the org is live again, and the snapshot above
		// carried the ARCHIVED state.
		if err := s.syncOrganization(ctx, updated); err != nil {
			return updated, fmt.Errorf("%w: org.upsert after unarchiving org %d failed: %w",
				ErrPersonalOrgIncomplete, org.ID, err)
		}
		org = updated
	}
	return org, nil
}

// assertNamedOrgBelongsToThisHandshake is the guard on the knownOrgID fast path.
//
// That path is the only one of the three that resolves an org by RAW NUMERIC ID.
// Layer 2 looks up the intent's own derived slug and layer 3 returns only a
// personal org whose OWNER_ID ALREADY NAMES THIS USER, so both can only ever
// return a row that already belongs to this handshake. Layer 1 takes whatever id the auth intent row
// carries and hands it to reconcilePersonalOrg, which grants ownerUserID RBAC
// OWNER — so a wrong id there is "silently make an arbitrary user the owner of
// an arbitrary organization".
//
// TWO checks, because the obvious one is not enough. Refusing merely
// non-personal orgs still lets a corrupted id name SOMEBODY ELSE'S personal org:
// that slug does carry the prefix, so a prefix test passes and user A is granted
// ownership of user B's personal org. The prefix is a shape check, not a binding
// check.
//
// So the org must additionally be one this handshake could legitimately have
// reached, which is exactly the union of what makes layers 2 and 3 safe:
//
//   - it carries THIS intent's derived slug (the org this intent minted — the
//     crash-repair case, where the row exists but the owner grant failed, so
//     there is no membership to find), or
//   - it is the personal org this user ALREADY OWNS — owner_id names them (PP-4
//     convergence: layer 3 adopted an org minted by one of the user's earlier
//     intents, and the driver then reported it as this intent's organization_id).
//
// "Owns", not "is a member of". Membership of a personal org is what an
// invitation grants, so a user invited into somebody else's personal org is a
// member of one; accepting that would let a corrupted id naming their host's
// org pass this guard and make them its owner. findPersonalOrgForOwner tests
// owner_id for exactly this reason.
//
// Anything else is corruption, and corruption here is a privilege escalation
// rather than a stuck handshake, so it is refused loudly instead of repaired.
func (s *Service) assertNamedOrgBelongsToThisHandshake(ctx context.Context, intentID, slug string, ownerUserID uint, existing *Organization) error {
	refuse := func(why string) error {
		log.Error().
			Str("intent_id", intentID).
			Uint("org_id", existing.ID).
			Str("org_slug", existing.Slug).
			Uint("owner_user_id", ownerUserID).
			Str("reason", why).
			Msg("PAGE: provisioning intent names an organization it does not own; refusing to grant ownership")
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("provisioning intent %s names organization %d, which %s; refusing to grant ownership",
				intentID, existing.ID, why),
			nil, "b4f7c920-8e13-4d5a-96b2-1c0af73e6d84")
	}

	if !IsPersonalOrg(existing) {
		return refuse("is not a personal organization")
	}
	if existing.Slug == slug {
		return nil
	}
	// Personal, but minted by a DIFFERENT intent. Legitimate only when it is
	// this user's own personal org.
	owned, err := s.findPersonalOrgForOwner(ctx, ownerUserID)
	if err != nil {
		// A failed read is not evidence of anything. Report it as itself so the
		// driver retries, rather than converting it into a refusal that reads
		// like corruption.
		return err
	}
	if owned == nil || owned.ID != existing.ID {
		return refuse("is a personal organization belonging to another user")
	}
	return nil
}

// findPersonalOrgForOwner returns the personal organization this user OWNS —
// the one whose organizations.owner_id names them — or nil.
//
// OWNERSHIP, NOT MEMBERSHIP, is the test, because every caller hands the result
// to reconcilePersonalOrg, which grants ownerUserID RBAC OWNER and rewrites
// owner_id to them. Membership of a personal org is not proof of owning it: a
// personal org can invite members like any other, so a user who was merely
// invited into somebody else's personal org is a member of one. An earlier
// version of this lookup fell back to "any personal org the user is a member
// of" when no owned one was found, and step 3 of EnsurePersonalOrganization
// then reconciled onto it — so that invited user's own first-key intent
// silently made them the owner of their host's personal org, and
// assertNamedOrgBelongsToThisHandshake's "is it this user's own personal org"
// check accepted the same row for the same reason. Both are privilege
// escalations with an ordinary invitation as the trigger. A member who does
// not own a personal org has no personal org, as far as provisioning is
// concerned, and a fresh one is minted for them.
//
// Identified by the is_personal column, with the slug shape
// as the fallback IsPersonalOrg documents. It reads through the user's
// memberships, so it does NOT see a personal org the user was never granted
// membership on — the exact state an owner-grant failure leaves behind. That
// case is covered by the per-intent slug lookup, and the durable backstop is
// uq_organizations_personal_owner, which refuses the second row outright.
//
// Nor does it see a personal org the user is a member of whose owner_id is
// still NULL: the state a crash between the owner grant and recordPersonalOwner
// leaves, and the state a lost PP-4 race leaves on the loser. Neither needs the
// member fallback. The crashed intent's retry reaches its own row through the
// per-intent slug (step 2) and finishes writing owner_id there; a SECOND intent
// for the same user that arrives first mints a fresh org and takes owner_id,
// after which the first intent's retry finds its own row owner-less, sees the
// owner already holds a personal org, and converges on it (the step 2 loser
// path). The schema's backfill filled owner_id from the roster for every personal
// org that predates the column, so a live personal org with a roster and no
// owner_id is only ever one of those two transient shapes.
func (s *Service) findPersonalOrgForOwner(ctx context.Context, ownerUserID uint) (*Organization, error) {
	views, err := s.store.ListOrganizationsForUser(ctx, ownerUserID)
	if err != nil {
		return nil, err
	}
	for i := range views {
		o := &views[i].Organization
		if !IsPersonalOrg(o) {
			continue
		}
		if o.OwnerID != nil && *o.OwnerID == ownerUserID {
			found := *o
			return &found, nil
		}
	}
	return nil, nil
}
